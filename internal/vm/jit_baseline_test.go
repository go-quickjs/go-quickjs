//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/baseline"
)

func init() {
	// A compile's refusal by a failed check is a bug in the tests: the
	// interpreter would run the template and hide it.
	baseline.PanicOnRefusal = true
	// The package's tests' runtimes batch 256 instructions, the batch the
	// tests were written for, where the default's 1,024 would leave a small
	// program's templates queued at its end (TestBaselineBatch tests the
	// default).
	testDefaults = append(testDefaults, func(c *testConfig) { c.jit.blBatch = 256 })
}

// baselineForTest has the runtimes t makes from now on give every
// template baseline code at its first run, with the optimizing tier on or
// off.
func baselineForTest(t testing.TB, optimizing bool) {
	setTestSwitch(t, func(c *testConfig) {
		c.jit.baselineFirst = true
		c.jit.baselineOnly = !optimizing
	})
}

// baselineRunSrc runs src in a runtime that runs the JIT, its templates
// given baseline code at their first run, the optimizing tier off: the
// answer, and what the baseline tier compiled.
func baselineRunSrc(t testing.TB, src string) (string, *Runtime) {
	t.Helper()
	fn := compileForTest(t, src)
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	v, err := r.Run(fn)
	if err != nil {
		t.Fatalf("baseline: %v", err)
	}
	if r.frameDepth != 0 {
		t.Fatalf("baseline: frame depth %d left", r.frameDepth)
	}
	return r.strGo(v.String()), r
}

// TestBaselineTables checks the baseline table against the feedback
// table, as nativegen's stencil.go lays it out: every operation's entry
// the resume stub, the feedback table's slots past its operations', its
// operations' entries, its address; and the feedback table's last slot
// the baseline table's address.
func TestBaselineTables(t *testing.T) {
	t.Parallel()
	if nativeBaselineTable == 0 {
		t.Skip("no baseline table in this build")
	}
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	fbAt, btAt := nativeFeedback.addr, nativeBaselineTable
	fb := unsafe.Slice((*uintptr)(nativePtr(&fbAt)), blHandlerBase)
	bt := unsafe.Slice((*uintptr)(nativePtr(&btAt)), blHandlerBase+257)
	for op := 1; op < 256; op++ {
		if bt[op] != bt[0] {
			t.Fatalf("entry %d is not the resume stub's", op)
		}
	}
	for i := 256; i < blHandlerBase-1; i++ {
		if bt[i] != fb[i] {
			t.Fatalf("slot %d differs from the feedback table's", i)
		}
	}
	if fb[blHandlerBase-1] != nativeBaselineTable || bt[blHandlerBase-1] != nativeBaselineTable {
		t.Fatal("the feedback table's last slot is not the baseline table's address")
	}
	for op := range 256 {
		if bt[blHandlerBase+op] != fb[op] {
			t.Fatalf("handler slot of %d differs from the feedback table's entry", op)
		}
	}
	if bt[blHandlerBase+256] != nativeFeedback.addr {
		t.Fatal("the last slot is not the feedback table's address")
	}
}

// TestBaselineTyped runs the micro suite's asm.js kernels -- integer and
// float arithmetic, the heap's loads and stores of every view, module
// variables, calls between the module's functions and through its
// tables, a switch -- with their typed code given baseline code at the
// module's link, idle, marking and with every owned instruction a miss
// (QJS_BLSTRESS's 1): the typed interpreter's answers.
func TestBaselineTyped(t *testing.T) {
	t.Parallel()
	if nativeTypedBaselineTable == 0 || !blArch() {
		t.Skip("no typed baseline table in this build")
	}
	names := []string{"asm_crc32", "asm_copy", "asm_fnv", "asm_dot", "asm_fib", "asm_call_leaf", "asm_switch", "asm_table"}
	var call strings.Builder
	call.WriteString("var out = [];\n")
	for _, n := range names {
		fmt.Fprintf(&call, "global_res = undefined; out.push(%s(%d) + ' ' + global_res);\n", n, 300)
	}
	call.WriteString("out.join()")
	src := "var extra_asm = null;\n" + nativeKernelSource(t, append([]string{"extra_asm_kernels", "ExtraAsmKernels"}, names...)...) + call.String()
	want := nativeRunSrc(t, src, true)
	setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier, c.jit.baselineOnly = true, true })
	for _, stress := range []int32{0, 1} {
		for _, marking := range []bool{false, true} {
			setTestSwitch(t, func(c *testConfig) { c.jit.blStress = stress })
			nativeMarking(t, marking)
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.strGo(v.String()); got != want {
				t.Errorf("stress %d, marking %v: %s, want %s", stress, marking, got, want)
			}
			if r.jit.blTyped == 0 {
				t.Errorf("stress %d, marking %v: no typed baseline code made", stress, marking)
			}
			r.Close()
		}
	}
	nativeMarking(t, false)
}

// TestBaselineTypedTables checks the typed baseline table against the
// typed table, as nativegen's typedBaselineTable lays it out: every
// operation's entry the typed resume stub, the typed table's slots past its
// operations', its operations' entries, its address.
func TestBaselineTypedTables(t *testing.T) {
	t.Parallel()
	if nativeTypedBaselineTable == 0 || !blArch() {
		t.Skip("no typed baseline table in this build")
	}
	tyAt, btAt := nativeTyped.addr, nativeTypedBaselineTable
	ty := unsafe.Slice((*uintptr)(nativePtr(&tyAt)), blTypedHandlerBase)
	bt := unsafe.Slice((*uintptr)(nativePtr(&btAt)), blTypedHandlerBase+257)
	for op := 1; op < 256; op++ {
		if bt[op] != bt[0] {
			t.Fatalf("entry %d is not the resume stub's", op)
		}
	}
	if bt[0] == ty[0] {
		t.Fatal("the resume stub is the typed table's first entry")
	}
	for i := 256; i < blTypedHandlerBase; i++ {
		if bt[i] != ty[i] {
			t.Fatalf("slot %d differs from the typed table's", i)
		}
	}
	for op := range 256 {
		if bt[blTypedHandlerBase+op] != ty[op] {
			t.Fatalf("handler slot of %d differs from the typed table's entry", op)
		}
	}
	if bt[blTypedHandlerBase+256] != nativeTyped.addr {
		t.Fatal("the last slot is not the typed table's address")
	}
}

// TestBaselineKernels runs each native kernel in baseline code, every
// template compiled at its first run, with the collector idle and as while
// it marks: the Go table's answers, and the same exits marking or not.
func TestBaselineKernels(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector off.
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	nativeCounting(t)
	baselineForTest(t, false)
	for _, k := range nativeKernels {
		want, _ := nativeRunKernel(t, false, k.name, k.deps, k.n)
		var exits [2]int64
		nativeStill(t, k.name, func() {
			for i, on := range []bool{false, true} {
				nativeMarking(t, on)
				src := nativeKernelSource(t, append([]string{k.name}, k.deps...)...) +
					fmt.Sprintf("var ops = %s(%d); String(ops) + ' ' + String(global_res)", k.name, k.n)
				before := atomic.LoadInt64(&nativeCountsOf(t).enters)
				got, r := baselineRunSrc(t, src)
				if got != want {
					t.Errorf("%s (marking %v): %s, want %s", k.name, on, got, want)
				}
				exits[i] = atomic.LoadInt64(&nativeCountsOf(t).enters) - before
				if n, _, _, _, _ := r.jitBLStats(); n == 0 {
					t.Errorf("%s: no baseline code made", k.name)
				}
				r.Close()
			}
		})
		nativeMarking(t, false)
		if exits[0] != exits[1] {
			t.Errorf("%s: %d exits, %d while marking", k.name, exits[0], exits[1])
		}
	}
}

// TestBaselineMicroSuite runs every micro-benchmark -- QuickJS's
// microbench.js and ours, a few operations each -- in baseline code made at
// each template's first run, with the collector idle and as while it
// marks, and in the interpreter: each test's answer and global_res the
// interpreter's. The benchmarks reach most register operations, in loops
// whose code runs many times; a test whose answers differ between two
// runs of the interpreter (the clock) is left out. Every runtime draws
// Math.random's numbers from one seed (microSuiteSeed), the interpreter's
// and baseline code's alike, so that a test that draws them answers the
// same in each and is compared.
func TestBaselineMicroSuite(t *testing.T) {
	t.Parallel()
	baselineMicroSuite(t)
}

// TestBaselineStress runs the micro suite (TestBaselineMicroSuite) with
// every owned instruction run by its handler as a miss at every run, at
// every second and at every seventh (baseline.Template's Stress): every
// pc's resumption with the registers its block holds, and the paths
// after them, taken. Its cases run in parallel, beside each other alone,
// and the count is read once they have ended.
func TestBaselineStress(t *testing.T) {
	// Serial: reads a count of the process's (baseline.NearRetries),
	// which any test's baseline compiles may raise.
	t.Cleanup(func() {
		if n := baseline.NearRetries.Load(); n != 0 {
			// A template's jump made near (jmpNear, jccNear) that was
			// not: its compile made twice.
			t.Errorf("%d compiles made again for a near jump past its reach", n)
		}
	})
	for _, n := range []int32{1, 2, 7} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			t.Parallel()
			setTestSwitch(t, func(c *testConfig) { c.jit.blStress = n })
			baselineMicroSuite(t)
		})
	}
}

func baselineMicroSuite(t *testing.T) { baselineMicroSuiteWith(t, nil) }

// TestBaselineTieredStress runs the micro suite (TestBaselineMicroSuite)
// with both tiers on -- baseline code at each template's budget, the
// optimizing tier compiling at a function's first run -- under CI's JIT
// stress (a poll every three back edges, every seventh finishing the
// invocation in the interpreter): the optimizing tier's exits and
// deoptimizations go on in the interpreter's table or in baseline code,
// at any pc, and its code calls baseline code and is called by it. The
// interpreter's answers.
func TestBaselineTieredStress(t *testing.T) {
	t.Parallel()
	setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier = true })
	baselineMicroSuiteWith(t, func(r *Runtime) {
		regStressForTest(r, jitStressConfig{budget: 3, deopt: 7})
	})
}

// TestBaselineMicroSuiteBudget runs the micro suite
// (TestBaselineMicroSuite) with baseline code made at each template's
// budget, the optimizing tier off, as v8bench's -jitbaselineonly runs it:
// code made of what the feedback recorded by then -- BigInt sites among
// them, which the code makes itself once their lattice says so. The
// interpreter's answers.
func TestBaselineMicroSuiteBudget(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	baselineMicroSuiteWith(t, func(*Runtime) {})
}

// microSuiteSrc is a script of the micro suite's tests, QuickJS's and ours
// (internal/v8bench), that runs each with 24 and joins their answers, and
// the tests' names.
func microSuiteSrc(t testing.TB) (string, []string) {
	t.Helper()
	var defs string
	for _, f := range []string{"../v8bench/microbench.js", "../v8bench/microbench_extra.js"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		s := strings.ReplaceAll(string(b), "\r\n", "\n")
		if i := strings.LastIndex(s, "\nif (typeof scriptArgs === \"undefined\")"); i >= 0 {
			s = s[:i+1]
		}
		defs += s
	}
	var names []string
	for _, m := range regexp.MustCompile(`(?m)^function ([a-z][a-z0-9_]*)\(n\)`).FindAllStringSubmatch(defs, -1) {
		names = append(names, m[1])
	}
	quoted, _ := json.Marshal(names)
	src := "if (typeof console === 'undefined') globalThis.console = { log: function () {} };\n" + defs +
		"\nvar out = []; var names = " + string(quoted) + ";\n" +
		`for (var i = 0; i < names.length; i++) { global_res = undefined; try { out.push(String(globalThis[names[i]](24)) + " " + String(global_res)) } catch (e) { out.push(String(e)) } }
		out.join("\u0001")`
	return src, names
}

// baselineMicroSuiteWith is TestBaselineMicroSuite, each baseline
// runtime given setup's before it runs, where setup is not nil: then the
// runtime's tiers are the test's switches', not baselineForTest's.
func baselineMicroSuiteWith(t *testing.T, setup func(*Runtime)) {
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	src, names := microSuiteSrc(t)
	run := func(baseline bool) []string {
		var got string
		if baseline && setup != nil {
			r := newTestRuntime(t, microSuiteSeeded(Config{JIT: true}.withNative(true)))
			setup(r)
			v, err := r.Run(compileForTest(t, src))
			if err != nil {
				t.Fatal(err)
			}
			got = r.strGo(v.String())
			if n, _, _, _, _ := r.jitBLStats(); n == 0 {
				countErrorf(t, "no baseline code made")
			}
			if r.JITStats().Compiled == 0 && !r.jitTest.baselineOnly {
				countErrorf(t, "nothing compiled by the optimizing tier")
			}
			r.Close()
		} else if baseline {
			var r *Runtime
			got, r = microSuiteRun(t, src, Config{JIT: true}.withNative(true))
			if n, _, _, _, _ := r.jitBLStats(); n == 0 {
				countErrorf(t, "no baseline code made")
			}
			r.Close()
		} else {
			var r *Runtime
			got, r = microSuiteRun(t, src, nativeConfig(true))
			r.Close()
		}
		return strings.Split(got, "\x01")
	}
	want, again := run(false), run(false)
	if len(want) != len(names) || len(again) != len(names) {
		t.Fatalf("%d answers for %d tests", len(want), len(names))
	}
	if setup == nil {
		baselineForTest(t, false)
	}
	for _, marking := range []bool{false, true} {
		nativeMarking(t, marking)
		got := run(true)
		compared := 0
		for i, name := range names {
			if want[i] != again[i] {
				continue
			}
			compared++
			if got[i] != want[i] {
				t.Errorf("%s (marking %v): %s, want %s", name, marking, got[i], want[i])
			}
		}
		if marking {
			t.Logf("%d of %d tests compared", compared, len(names))
		}
	}
	nativeMarking(t, false)
	// The tests that draw Math.random's numbers are compared: their runs
	// drew the same. Unseeded, each runtime had drawn its own, and
	// random_shuffle, whose answer is one of a thousand, had been compared
	// only where the interpreter's two runs agreed by chance, about once in
	// a thousand suites, against baseline code that drew others: a wrong
	// answer, on any machine, of no tier's making.
	for i, name := range names {
		if (name == "random_shuffle" || name == "math_random") && want[i] != again[i] {
			t.Errorf("%s left out: the interpreter's two runs answered %s and %s", name, want[i], again[i])
		}
	}
}

// microSuiteSeed is the seed the micro suite's runtimes draw Math.random's
// numbers from (Config's RandomSeed).
const microSuiteSeed = 0x5eed

// microSuiteSeeded is cfg with Math.random seeded by microSuiteSeed.
func microSuiteSeeded(cfg Config) Config {
	cfg.RandomSeeded, cfg.RandomSeed = true, microSuiteSeed
	return cfg
}

// microSuiteRun runs src in a runtime of cfg, Math.random seeded
// (microSuiteSeeded): its answer, and the runtime, which the caller
// closes.
func microSuiteRun(t testing.TB, src string, cfg Config) (string, *Runtime) {
	t.Helper()
	fn := compileForTest(t, src)
	r := newTestRuntime(t, microSuiteSeeded(cfg))
	v, err := r.Run(fn)
	if err != nil {
		t.Fatalf("micro suite: %v", err)
	}
	if r.frameDepth != 0 {
		t.Fatalf("micro suite: frame depth %d left", r.frameDepth)
	}
	return r.strGo(v.String()), r
}

// TestBaselineTransitions runs code that enters and leaves baseline code
// other than by calls: generators stepped by for-of, by next, return and
// throw and by yield*, async functions resumed by the job queue,
// callbacks a built-in calls -- sort's comparator, map's and reduce's,
// replace's, JSON's reviver and replacer, Array.from's mapper, a proxy's
// traps, accessors a built-in reads -- and exceptions thrown through them,
// in baseline code made at the budget point, idle and marking: the
// interpreter's answers.
func TestBaselineTransitions(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `function* gen(n) { var s = 0; for (var i = 0; i < n; i++) { var got = yield i * 2 + s; s += got | 0; if (i == 7) try { yield "t" } finally { s += 100 } } return s }
	function* outer(n) { var r = yield* gen(n); yield r; return "done" }
	function drive(n, mode) {
		var g = mode == 2 ? outer(n) : gen(n), out = [], v, k = 0;
		try {
			while (!(v = g.next(k++)).done) { out.push(v.value); if (mode == 1 && k == 5) { out.push(JSON.stringify(g.return(42))); break } if (mode == 3 && k == 6) g.throw(new Error("x")) }
			out.push("ret", v.value);
		} catch (e) { out.push("caught", e.message) }
		return out.join(" ");
	}
	function forOf(n) { var s = 0; for (var v of gen(n)) { s += typeof v == "number" ? v : 1; if (s > 500) break } return s }
	var cbs = [];
	function cmp(a, b) { return (a % 7) - (b % 7) || a - b }
	function rev(k, v) { return typeof v == "number" ? v * 2 : v }
	function repl(k, v) { return typeof v == "string" ? v.toUpperCase() : v }
	var handler = { get(t, p) { return p in t ? t[p] * 3 : p.length }, has(t, p) { return p.length > 1 } };
	var acc = { get x() { return this.v + 1 }, set x(w) { this.v = w * 2 }, v: 1 };
	var out = [];
	for (var k = 0; k < 150; k++) {
		out.push(drive(12, k % 4), forOf(k));
		var arr = []; for (var i = 0; i < 20; i++) arr.push((i * 37 + k) % 23);
		out.push(arr.slice().sort(cmp).join(), arr.map(function (x, i) { return x * i }).join(), arr.reduce(function (s, x) { return s + x * 2 }, k));
		out.push("a1b22c333".replace(/[0-9]+/g, function (m, i) { return "<" + m.length + i + ">" }));
		out.push(JSON.stringify(JSON.parse('{"a":1,"b":[2,3],"c":"s"}', rev), repl), Array.from({length: 5}, function (_, i) { return i * k }).join());
		var p = new Proxy({a: 1, bb: 2}, handler); out.push(p.a, p.bb, p.zzz, "q" in p, "qq" in p);
		acc.x = k; out.push(acc.x, Object.assign({}, acc).x);
		try { arr.forEach(function (x) { if (x == 22) throw new Error("e" + x) }) } catch (e) { out.push(e.message) }
	}
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineAsync runs async functions whose awaits suspend and the job
// queue resumes -- values, promises resolved and rejected, a for await,
// an async generator -- in baseline code made at the budget point, idle
// and marking: the interpreter's answers, read after the jobs ran.
func TestBaselineAsync(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `async function af(n) { var s = 0; for (var i = 0; i < n; i++) { s += await (i % 3 ? i : Promise.resolve(i * 2)); if (i == 9) try { await Promise.reject(new Error("r")) } catch (e) { s += 7 } } return s }
	async function* ag(n) { for (var i = 0; i < n; i++) { yield i; await null; yield i * 10 } }
	async function fa(n) { var s = 0; for await (var v of ag(n)) s += v; return s }
	var asyncOut = [];
	for (var k = 0; k < 80; k++) { af(k % 14).then(function (v) { asyncOut.push(v) }); fa(k % 6).then(function (v) { asyncOut.push("f" + v) }) }
	""`
	read := compileForTest(t, "asyncOut.join()")
	run := func(cfg Config) string {
		r := newTestRuntime(t, cfg)
		defer r.Close()
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		if err := r.DrainJobs(); err != nil {
			t.Fatal(err)
		}
		v, err := r.Run(read)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.JIT {
			if n, _, _, _, _ := r.jitBLStats(); n == 0 {
				t.Error("no baseline code made")
			}
		}
		return r.strGo(v.String())
	}
	want := run(nativeConfig(true))
	if want == "" {
		t.Fatal("no async function finished")
	}
	for _, marking := range []bool{false, true} {
		nativeMarking(t, marking)
		if got := run(Config{JIT: true}.withNative(true)); got != want {
			t.Errorf("baseline (marking %v):\n%s\nwant\n%s", marking, got, want)
		}
	}
	nativeMarking(t, false)
}

// TestBaselineFastPaths and TestBaselineCalls run nativeFastSrc and
// nativeCallsSrc in baseline code: the Go table's answers, with the
// collector idle and as while it marks.
func TestBaselineFastPaths(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector off.
	baselineSame(t, nativeFastSrc)
}

func TestBaselineCalls(t *testing.T) {
	// Serial: counts native exits (nativeCounting), which holds the
	// collector off.
	baselineSame(t, nativeCallsSrc)
}

func baselineSame(t *testing.T, src string) {
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	nativeCounting(t)
	baselineForTest(t, false)
	want := nativeRunSrc(t, src, false)
	for _, marking := range []bool{false, true} {
		nativeMarking(t, marking)
		got, r := baselineRunSrc(t, src)
		if got != want {
			t.Errorf("baseline (marking %v):\n%s\nwant\n%s", marking, got, want)
		}
		r.Close()
	}
	nativeMarking(t, false)
}

// TestBaselineCallCases runs each of nativeCallCases in baseline code:
// rhCallW's answers.
func TestBaselineCallCases(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	baselineForTest(t, false)
	for _, c := range nativeCallCases {
		src := c.src + "; String(run(64))"
		want := nativeRunSrc(t, src, false)
		got, r := baselineRunSrc(t, src)
		if got != want {
			t.Errorf("%s: %s, want %s", c.name, got, want)
		}
		r.Close()
	}
}

// TestBaselineFused runs the fused operations the feedback dispatcher runs
// unfused -- instanceof_next and get_global_instanceof -- in baseline
// code: their handler is the unfused operation's (blUnfused), whose
// feedback-table entry the baseline table's is not. Box2D's load had
// looped in the resume stub on get_global_instanceof.
func TestBaselineFused(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	baselineForTest(t, false)
	src := `function C() {} var objs = [new C(), {}, new C(), 1];
	function f(o) { var n = 0; if (o instanceof C) n++; if (o instanceof Object) n += 2; return n }
	var s = 0; for (var i = 0; i < 400; i++) s += f(objs[i & 3]); String(s)`
	want := nativeRunSrc(t, src, false)
	got, r := baselineRunSrc(t, src)
	r.Close()
	if got != want {
		t.Errorf("baseline: %s, want %s", got, want)
	}
}

// TestBaselineFeedbackSame runs functions of every kind of operand the
// lattice records, and element reads and writes, once in the feedback
// dispatcher's interpreter and once in baseline code made at their first
// run: the same lattice bytes and the same back edges' and runs' counts,
// which the optimizing tier reads.
func TestBaselineFeedbackSame(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	src := `function f(n) {
		var s = 0, d = 0.5, str = "", b = 1n, a = [1, 2, 3], o = {x: 1}, u = new Uint8Array(4);
		var ts = [u, new Float32Array(2)], ms = [[1], u, new Int16Array(1)];
		for (var i = 0; i < n; i++) {
			s = (s + i) | 0; d = d * 1.5 - i; str = str + i;
			if (i & 1) b = b + 2n;
			if (s < d) s++;
			a[i & 3] = a[(i + 1) & 3] + 1; u[i & 3] = i; o.x = o.x + a[0];
			if (s === d || str === "x") s--;
			s += u[(i + 2) & 3] + ts[i & 1][1] + ts[(i >> 2) & 1][i & 1] + ms[i % 3][0];
			s = (s + d) | 0; d = (d - s) | 0; s = (s + 3) | 0; a[0] = a[1]++; d = a[1]--;
			d = s % 7; o.x += 2; a[i & 3] += 1; a[2] += d;
			s = (s + (-i)) | 0; d = -o.x + d; s = (s + ((-s) | 0)) | 0;
		}
		return s + d + str.length + Number(b) + a.length + o.x + u[0];
	}`
	run := func(baseline bool) []uint8 {
		var cfg Config
		cfg.JIT = true
		r := newTestRuntime(t, cfg.withNative(true))
		defer r.Close()
		r.jitState().blOnly = true
		r.jit.blFirst = baseline
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		cl := jitClosureOfForTest(t, r, "f")
		if baseline && cl.jitBL != nil {
			t.Fatal("compiled before its first run")
		}
		if _, err := r.Run(compileForTest(t, "f(200); f(300)")); err != nil {
			t.Fatal(err)
		}
		if baseline && cl.jitBL == nil {
			t.Fatal("no baseline code")
		}
		return append([]uint8(nil), cl.jitRegOps...)
	}
	want, got := run(false), run(true)
	if string(got) != string(want) {
		t.Errorf("lattice in baseline code %v, in the interpreter %v", got, want)
	}
}

// TestBaselineEquality runs ==, !=, === and !== of every kind of pair in
// baseline code: the interpreter's answers.
func TestBaselineEquality(t *testing.T) {
	t.Parallel()
	baselineForTest(t, false)
	src := `var vals = [0, -0, 1, 1.5, NaN, "1", "a", "a" + "", true, false, null, undefined, {}, [], 1n, 2n ** 70n, Symbol.iterator];
	vals.push(vals[12]);
	function f(a, b) { var n = 0;
		if (a == b) n += 1; if (a != b) n += 2; if (a === b) n += 4; if (a !== b) n += 8;
		if (a === 1) n += 16; if (a !== 1) n += 32; if (a == 1) n += 64; if (a != 1) n += 128;
		return n; }
	var out = [];
	for (var k = 0; k < 20; k++) for (var i = 0; i < vals.length; i++) for (var j = 0; j < vals.length; j++) out.push(f(vals[i], vals[j]));
	out.join(",")`
	want := nativeRunSrc(t, src, false)
	got, r := baselineRunSrc(t, src)
	r.Close()
	if got != want {
		t.Errorf("baseline differs from the interpreter")
	}
}

// baselineTierForTest has the runtimes t makes from now on give each
// template baseline code at its budget point, the optimizing tier off: the
// compile reads the feedback the interpreter recorded first.
func baselineTierForTest(t testing.TB) {
	setTestSwitch(t, func(c *testConfig) {
		c.jit.baselineOnly, c.jit.baselineTier = true, true
	})
}

// TestBaselineElements reads lengths and elements of every kind of
// receiver and index in baseline code made at the budget point, after the
// receivers' first kinds were recorded: the interpreter's answers.
func TestBaselineElements(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `function arr(n) { var a = []; for (var i = 0; i < n; i++) a.push(i * 1.5); return a; }
	var objs = [arr(5), arr(0), [1, , 3], "hello", "", new Uint8Array(3), {length: 7, 0: "x"}, (function () { return arguments })(4, 5)];
	var sparse = []; sparse[100000] = 1; objs.push(sparse);
	function f(o, i) { var s = o.length; var e = o[i]; return String(s) + ":" + String(e); }
	var out = [];
	for (var k = 0; k < 30; k++) out.push(f(objs[0], k % 7));
	for (var k = 0; k < 30; k++) for (var j = 0; j < objs.length; j++) for (var i of [0, 1, 2, -1, 1.5, 4294967296, NaN]) out.push(f(objs[j], i));
	out.join(",")`
	baselineSameMarking(t, src)
}

// baselineSameMarking runs src in baseline code, with the collector idle
// and as while it marks: the interpreter's answer, and baseline code made.
func baselineSameMarking(t *testing.T, src string) {
	want := nativeRunSrc(t, src, false)
	for _, marking := range []bool{false, true} {
		nativeMarking(t, marking)
		got, r := baselineRunSrc(t, src)
		if got != want {
			t.Errorf("baseline (marking %v) differs from the interpreter:\n%s\nwant\n%s", marking, got, want)
		}
		if n, _, _, _, _ := r.jitBLStats(); n == 0 {
			t.Errorf("marking %v: no baseline code made", marking)
		}
		r.Close()
	}
	nativeMarking(t, false)
}

// TestBaselineProps reads properties own and inherited, methods, getters,
// and through chains that change, in baseline code made at the budget
// point: the interpreter's answers.
func TestBaselineProps(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `function P(x) { this.x = x } P.prototype.m = function () { return this.x + 1 }; P.prototype.k = 5;
	function Q(x) { this.x = x; this.y = 2 } Q.prototype = Object.create(P.prototype); Q.prototype.n = function () { return 7 };
	var g = { get x() { return 9 } }; var objs = [new P(1), new Q(2), {x: 3, m: function () { return -1 }}, g, Object.create(new Q(4))];
	function f(o) { var s = o.x; var t = o.k; var u = o.m(); return String(s) + "/" + String(t) + "/" + String(u); }
	var out = [];
	for (var i = 0; i < 40; i++) out.push(f(objs[0]));
	for (var i = 0; i < 40; i++) for (var j = 0; j < objs.length; j++) { if (i == 20) P.prototype.k = 6; if (i == 30) P.prototype.m = function () { return 0 }; try { out.push(f(objs[j])) } catch (e) { out.push(e.name) } }
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselinePoly reads and writes the properties of objects of several
// shapes at one site in baseline code made at the budget point: the
// interpreter's answers.
func TestBaselinePoly(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `var objs = [{x: 1}, {a: 0, x: 2}, {b: 0, c: 0, x: 3}, {x: 4, y: 5}, {d: 1, e: 2, f: 3, x: 6}, Object.create({x: 7})];
	function f(o, v) { var s = o.x; o.x = v; return s + o.x; }
	var out = [];
	for (var i = 0; i < 300; i++) out.push(f(objs[i % objs.length], i));
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselinePolyAdditions adds properties at sites that meet objects of
// several shapes, as a constructor's stores do for several new.targets, in
// baseline code made at the budget point -- an addition past the object's
// room, to an object that is not extensible, and one a setter or a
// read-only property of the prototype, defined later, takes -- with the
// collector idle and as while it marks: the interpreter's answers.
func TestBaselinePolyAdditions(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `var protos = [{}, {}, {}]; var ran = 0;
	function add(o, v) { o.x = v; o.y = {v: v}; o.z = "s" + v; return o }
	function show(o) { return Object.keys(o).join("") + "/" + o.x + "/" + (o.y && o.y.v) + "/" + o.z }
	var out = [];
	for (var i = 0; i < 400; i++) {
		if (i == 250) Object.defineProperty(protos[1], "x", {set(v) { ran++ }, get() { return "g" }, configurable: true});
		if (i == 300) Object.defineProperty(protos[2], "y", {value: "ro", writable: false});
		if (i == 350) delete protos[1].x;
		var o = Object.create(protos[i % 3]);
		if (i % 7 == 6) Object.preventExtensions(o);
		if (i % 5 == 4) for (var j = 0; j < 8; j++) o["p" + j] = j;
		out.push(show(add(o, i)), ran);
	}
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselinePolyAdditionsStay adds properties to objects of two shapes by
// turns at each site: once both have an entry, baseline code makes every
// addition itself, neither its handler's nor Go's.
func TestBaselinePolyAdditionsStay(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	setTestSwitch(t, func(c *testConfig) { c.jit.blCount, c.jit.blStress = true, -1 })
	src := `function A(o, v) { o.x = v; o.y = 1; return o }
	var P = {p: 1}, Q = {q: 1}, s = 0;
	for (var i = 0; i < 4000; i++) { var o = A(Object.create(i & 1 ? P : Q), i); s += o.x + o.y }
	String(s)`
	want := nativeRunSrc(t, src, false)
	got, r := baselineRunSrc(t, src)
	defer r.Close()
	if got != want {
		t.Fatalf("baseline %s, want %s", got, want)
	}
	if n := r.jit.blMisses[bytecode.RSetProp]; n > 100 {
		countErrorf(t, "set_prop missed into its handler %d times in 8,000 additions, want at most 100", n)
	}
}

// TestBaselineGlobals reads globals in baseline code made at the budget
// point -- var and function bindings, ones redefined, deleted, made
// accessors and added later -- with the collector idle and as while it
// marks: the interpreter's answers.
func TestBaselineGlobals(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `var g1 = 1, g2 = {v: 2}; globalThis.g3 = "s"; globalThis.g6 = 6;
	function f() { var r = []; try { r.push(g1, g2.v, g3, g6, typeof g4 === "undefined" ? "u" : g4); r.push(g5) } catch (e) { r.push(e.name) } return r.join("/"); }
	var out = [];
	for (var i = 0; i < 60; i++) {
		if (i == 20) g1 = 1.5;
		if (i == 25) globalThis.g4 = {};
		if (i == 30) delete globalThis.g3;
		if (i == 35) globalThis.g3 = 7;
		if (i == 40) Object.defineProperty(globalThis, "g6", {get() { return "getter" }, configurable: true});
		if (i == 45) globalThis.g5 = i;
		out.push(f());
	}
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineGlobalWrites writes globals -- numbers, strings and
// objects, a var's and a property's, one made read-only, an accessor's,
// one deleted and made again, an undeclared one in sloppy and strict
// code -- in baseline code made at the budget point, with the collector
// idle and as while it marks: the interpreter's answers.
func TestBaselineGlobalWrites(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `var w1 = 0, w2 = null, setterRuns = 0; globalThis.w3 = 1;
	function f(i) { w1 = i * 1.5; w2 = {i: i}; w3 = "s" + i; w1 = w1 + 1; return w1 + "/" + w2.i + "/" + w3 }
	function g(i) { "use strict"; try { w4 = i; return "w4=" + w4 } catch (e) { return e.name } }
	function h(i) { w5 = i; return w5 }
	var out = [];
	for (var i = 0; i < 60; i++) {
		if (i == 20) Object.defineProperty(globalThis, "w3", {value: "ro", writable: false, configurable: true});
		if (i == 25) Object.defineProperty(globalThis, "w3", {value: 3, writable: true, configurable: true});
		if (i == 30) Object.defineProperty(globalThis, "w3", {set(v) { setterRuns++ }, get() { return "acc" }, configurable: true});
		if (i == 35) { delete globalThis.w3; globalThis.w3 = 0 }
		if (i == 40) globalThis.w4 = 0;
		if (i == 45) delete globalThis.w5;
		out.push(f(i), g(i), h(i), setterRuns);
	}
	out.push(w1, w2.i, w3, w4, w5);
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineUpdates runs postfix updates whose value is used
// (post_inc, post_dec), the int32 sums and differences of (x + y) | 0
// (add_i32, sub_i32, add_imm_i32) and compare-and-branches with a
// captured bound (jlt_upval and its kin), of numbers past 2^31 and 2^63,
// NaN, -0, the infinities, strings, BigInts and objects, in baseline code
// made at the budget point: the interpreter's answers.
func TestBaselineUpdates(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `var vals = [0, -0, 1.5, -1.5, 2147483647, 2147483648, -2147483649, 4294967296.5, 9.3e18, 1e300, NaN, Infinity, -Infinity, "7", "x", null, undefined, true, {valueOf() { return 3 }}, 5n];
	function post(v) { var a = [0, 0, 0], x = v, y = v; try { a[x++] = 1; a[y--] = x; a[x--] = y; return [x, y, a[0], a[1], a[2]].map(String).join(" ") } catch (e) { return e.name } }
	function i32(v, w) { var a = []; try { a.push((v + w) | 0, (v - w) | 0, (v + 5) | 0, (v - 7) | 0, (v + 2147483647) | 0) } catch (e) { a.push(e.name) } return a.map(String).join(" ") }
	function bound(n) { var r = 0; function f(m) { for (var i = 0; i < n; i++) { r++; if (i > 20) break } for (var j = m, c = 0; j <= n; j += 1.5) { r += 2; if (j > 40 || ++c > 30) break } for (var k = 0; !(k < n); k--) { r++; if (k < -2) break } for (var q = 9; !(q <= n); q--) { r += 3; if (q < -9) break } return r } return f }
	function doWhile(n) { var r = 0; function f(x) { var i = 0, s = x * 2; do { s = s + x; i++ } while (i < n); var j = 0; do { s = s - 1; j += 2 } while (!(j >= n) && j < 50); return s } return f }
	var out = [];
	for (var k = 0; k < 40; k++) out.push(doWhile(k % 7)(k + 0.5), doWhile(k * 1.5)(k));
	for (var k = 0; k < 4; k++) for (var i = 0; i < vals.length; i++) {
		out.push(post(vals[i]));
		for (var j = 0; j < vals.length; j += 3) out.push(i32(vals[i], vals[j]));
		try { out.push(bound(vals[i])(vals[(i + k) % vals.length])) } catch (e) { out.push(e.name) }
	}
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineCompoundUpdates runs o.x += v, o.x += 3 (add_prop,
// add_prop_imm), a[2] += v, a[i] += v and a[i] += 3 (add_index_k,
// add_index, add_index_imm) of numbers, NaN, strings and objects, on
// objects of other shapes, frozen, with accessors, on arrays with holes,
// shared literal elements, mapped arguments and typed arrays, and a % b
// of every sign, zero, -0, fractions and what is no number, in baseline
// code made at the budget point: the interpreter's answers.
func TestBaselineCompoundUpdates(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `var vals = [1, -2.5, NaN, 0, -0, 2147483647, "s", null, {valueOf() { return 4 }}, 7n];
	function lit() { return [1, 2, 3, 4] }
	function args(a, b, c) { return arguments }
	function prop(o, v) { try { o.x += v; o.x += 3; return String(o.x) } catch (e) { return e.name } }
	function elem(a, i, v) { try { a[2] += v; a[i] += v; a[i] += 3; return String(a[2]) + "/" + String(a[i]) } catch (e) { return e.name } }
	function mod(a, b) { try { var r = a % b; return Object.is(r, -0) ? "-0" : String(r) } catch (e) { return e.name } }
	var out = [];
	for (var k = 0; k < 30; k++) {
		var objs = [{x: 1}, {y: 0, x: 2}, Object.freeze({x: 3}), {get x() { return 5 }, set x(v) {}}, {x: "q"}, {}, Object.create({x: 9})];
		var arrs = [[1, 2, 3, 4], [1, , 3, , 5], lit(), args(1, 2, 3), new Float64Array(4), new Int8Array(4), Object.freeze([1, 2, 3]), [1, 2, "s", 4], {2: 1, 1: 1}];
		for (var i = 0; i < objs.length; i++) out.push(prop(objs[i], vals[(k + i) % vals.length]));
		for (var i = 0; i < arrs.length; i++) out.push(elem(arrs[i], (k + i) % 5, vals[(k + i) % vals.length]));
		for (var i = 0; i < vals.length; i++) out.push(mod(vals[i], vals[(i + k) % vals.length]), mod(k * 7 - 50, (i % 5) - 2), mod(k + 0.5, 3));
	}
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineArrayLengthAndHoles truncates arrays by their length --
// of numbers, strings and objects, holey, a literal's shared elements,
// frozen, with a length made read-only, given the same length, a longer
// one, a fraction, -1 and what is no number -- writes the length of
// objects that are no arrays, and fills holes, last first, of arrays
// plain, frozen, non-extensible and under prototypes with elements,
// index keys and indexed setters, in baseline code made at the budget
// point, with the collector idle and as while it marks: the
// interpreter's answers.
func TestBaselineArrayLengthAndHoles(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `function lit() { return [1, 2, 3, 4, 5] }
	var lens = [3, 5, 0, 7, 2.5, -1, "2", null, 4];
	function trunc(a, n) { try { a.length = n; return a.length + ":" + Array.prototype.join.call(a, "|") } catch (e) { return e.name } }
	function fill(a, n, v) { try { for (var i = n - 1; i >= 0; i--) a[i] = v + i; return a.length + ":" + Array.prototype.join.call(a, "|") } catch (e) { return e.name } }
	var setterRuns = 0;
	var protoIdx = Object.create(Array.prototype); protoIdx[2] = "p";
	var protoSet = Object.create(Array.prototype); Object.defineProperty(protoSet, 1, {set(v) { setterRuns++ }, get() { return "g" }});
	var out = [];
	for (var k = 0; k < 30; k++) {
		var ro = [1, 2, 3, 4, 5]; Object.defineProperty(ro, "length", {writable: false});
		var arrs = [[1, 2, 3, 4, 5], ["a", {}, "c", [], "e"], [1, , 3, , 5], lit(), Object.freeze([1, 2, 3, 4, 5]), ro, {length: 5, 0: 1}, Object.assign([1, 2, 3, 4, 5], {x: 1})];
		for (var i = 0; i < arrs.length; i++) out.push(trunc(arrs[i], lens[(k + i) % lens.length]));
		var a = new Array(5); var ne = new Array(5); Object.preventExtensions(ne);
		var pi = new Array(5); Object.setPrototypeOf(pi, protoIdx); var ps = new Array(5); Object.setPrototypeOf(ps, protoSet);
		var fz = Object.freeze(new Array(5)); var sp = new Array(5); sp[100] = 1;
		var holes = [a, ne, pi, ps, fz, sp, [1, , 3, , 5], lit(), k > 20 ? new Int8Array(5) : new Array(3)];
		for (var i = 0; i < holes.length; i++) out.push(fill(holes[i], 5, k > 15 ? "s" : k));
		out.push(setterRuns);
	}
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineCharCodeAt reads code units (char_code_at) of ASCII
// strings, strings with code units past 0x7F, ropes and what is no
// string, at positions in range, fractional, negative, past the end, NaN
// and what is no number, with String.prototype.charCodeAt the built-in,
// replaced, a bound one and put back, in baseline code made at the
// budget point: the interpreter's answers.
func TestBaselineCharCodeAt(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `var orig = String.prototype.charCodeAt;
	function codes(s, from, n) { var r = []; for (var i = from; i < from + n; i += 0.75) r.push(s.charCodeAt(i)); return r.join(" ") }
	function at(s, i) { var j = i; return s.charCodeAt(j) }
	var strs = ["hello", "héllo wörld 中", "界\ud800語\udfff", "", "x"];
	var idx = [0, 1.9, -1, 4, 5, 100, NaN, "2", null, undefined, {valueOf() { return 1 }}, -0.5];
	var out = [];
	for (var k = 0; k < 40; k++) {
		if (k == 20) String.prototype.charCodeAt = function (i) { return "own" + i };
		if (k == 25) String.prototype.charCodeAt = orig;
		if (k == 30) String.prototype.charCodeAt = orig.bind("bound");
		if (k == 35) String.prototype.charCodeAt = orig;
		var rope = "ab" + k + "cdÿ" + "ef";
		var all = strs.concat([rope]);
		for (var i = 0; i < all.length; i++) { out.push(codes(all[i], -1, 9)); for (var j = 0; j < idx.length; j++) out.push(String(at(all[i], idx[j]))) }
		try { out.push(codes(12345, 0, 3)) } catch (e) { out.push(e.name) }
	}
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineForOf steps for-of loops (iter_next) over dense arrays,
// arrays with holes, sparse ones, arrays grown and shrunk while their
// loop runs, an array whose iterator is replaced, generators, strings,
// Maps and Sets, left by break and by a throw, in baseline code made at
// the budget point: the interpreter's answers.
func TestBaselineForOf(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `function sum(it, stop) { var s = "", n = 0; try { for (var v of it) { s += "," + String(v); if (++n == stop) break; if (v === "throw") throw new Error("t") } } catch (e) { s += "!" + e.message } return s }
	function grow(a) { var s = 0; for (var v of a) { s += v; if (a.length < 12) a.push(v + 1) } return s }
	function shrink(a) { var s = 0; for (var v of a) { s += v; a.length = Math.max(0, a.length - 2) } return s }
	function* gen(n) { for (var i = 0; i < n; i++) yield i * 2 }
	var out = [];
	for (var k = 0; k < 40; k++) {
		var replaced = [1, 2, 3]; if (k > 20) replaced[Symbol.iterator] = function* () { yield "own" };
		var sparse = [1, 2]; sparse[50] = 3;
		var its = [[1, 2, 3, k], [1, , 3], sparse, ["a", {}, null, undefined, 1.5], [], replaced, gen(k % 5), "héllo", new Map([[1, 2]]), new Set([k, k + 1]), ["x", "throw", "y"]];
		for (var i = 0; i < its.length; i++) out.push(sum(its[i], (k % 6) + 1));
		out.push(grow([k, 1]), shrink([1, 2, 3, 4, 5, 6, 7]));
	}
	out.join(";")`
	baselineSameMarking(t, src)
}

// TestBaselineAdditions adds properties in baseline code made at the
// budget point -- constructors' fields, past the linear scan's values, to
// objects made non-extensible, frozen or sealed, under a prototype that
// gains a setter or a read-only property, at polymorphic sites -- with the
// collector idle and as while it marks: the interpreter's answers.
func TestBaselineAdditions(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `"use strict";
	function P(a, b) { this.a = a; this.b = b; this.c = a + b; }
	function Big(n) { this.p0 = n; this.p1 = n; this.p2 = n; this.p3 = n; this.p4 = n; this.p5 = n; this.p6 = n; this.p7 = n; this.p8 = n; this.p9 = n; this.p10 = {n: n}; }
	function add(o, v) { o.z = v; return o.z; }
	var out = [];
	for (var i = 0; i < 80; i++) {
		if (i == 40) Object.defineProperty(P.prototype, "c", {set(v) { this._c = v * 2 }, get() { return this._c }, configurable: true});
		if (i == 50) Object.defineProperty(P.prototype, "b", {value: 0, writable: false, configurable: true});
		try { var p = new P(i, 1); out.push(p.a + "/" + p.b + "/" + p.c) } catch (e) { out.push(e.name) }
		var b = new Big(i); out.push(b.p9 + b.p10.n);
		var shapes = [{}, {k: 1}, {k: 1, j: 2}, Object.preventExtensions({}), Object.freeze({z: 1}), Object.seal({}), [], function () {}];
		for (var o of shapes) { try { out.push(add(o, i)) } catch (e) { out.push(e.name) } }
	}
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselinePolyProto reads, at one site, properties that objects of
// several shapes inherit from prototypes, one, two and three levels up,
// some of which change, in baseline code made at the budget point: the
// interpreter's answers.
func TestBaselinePolyProto(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `function A() { this.a = 1 } A.prototype.m = function () { return "A" };
	function B() { this.b = 1; this.c = 2 } B.prototype = Object.create(A.prototype); B.prototype.k = 3;
	function C() { this.d = 1 } C.prototype = Object.create(B.prototype);
	var objs = [new A(), new B(), new C(), {m: function () { return "own" }}, Object.create(null)];
	function f(o) { var m = o.m; return (typeof m === "function" ? m.call(o) : String(m)) + "/" + String(o.k); }
	var out = [];
	for (var i = 0; i < 120; i++) {
		if (i == 60) A.prototype.m = function () { return "A2" };
		if (i == 80) B.prototype.m = function () { return "B" };
		if (i == 100) delete B.prototype.k;
		out.push(f(objs[i % objs.length]));
	}
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineBitwise runs every bitwise operator and shift, of two
// registers and of an immediate, over numbers in and out of the int32 and
// the 2^63 ranges, NaN, the infinities, -0 and what is no number, in
// baseline code made at the budget point: the interpreter's answers.
func TestBaselineBitwise(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `var vals = [0, -0, 1, -1, 1.5, -1.5, 31, 32, 33, -33, 2147483647, 2147483648, -2147483648, -2147483649, 4294967295, 4294967296, 4294967301, 9007199254740993, 1e20, -1e20, 9.3e18, NaN, Infinity, -Infinity, "7", null, true, 2n];
	function f(a, b) { try { return [a & b, a | b, a ^ b, a << b, a >> b, a >>> b, a & 0xff, a | 16, a ^ -1, a << 3, a >> 33, a >>> 0, a >>> 31].join(" ") } catch (e) { return e.name } }
	var nums = [0, -0, 3, -7, 2147483648, 9223372036854775807, -9223372036854775808, 9223372036854777856, -9223372036854777856, 1.8446744073709552e19, 1e20, -1e20, 4.3e21, 3.6893488147419103e19 + 2048 * 4096, 1.7976931348623157e308, -1.7976931348623157e308, 5e-324, NaN, Infinity, -Infinity, 123456789012345680000];
	function g(a, b) { return [a & b, a | b, a ^ b, a << b, a >> b, a >>> b, a & 0xff, a | 0, a >>> 0, (a + b) | 0, (a - b) | 0, (a + 7) | 0].join(" ") }
	var out = [];
	for (var k = 0; k < 3; k++) for (var i = 0; i < vals.length; i++) for (var j = 0; j < vals.length; j++) out.push(f(vals[i], vals[j]));
	for (var k = 0; k < 3; k++) for (var i = 0; i < nums.length; i++) for (var j = 0; j < nums.length; j++) out.push(g(nums[i], nums[j]));
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineNullConst runs == null, === null and their negations over
// every kind of value, and loads constants of every kind, in baseline code
// made at the budget point: the interpreter's answers.
func TestBaselineNullConst(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `var vals = [0, 1.5, NaN, "", "s", null, undefined, {}, [], true, false, 2n, Symbol.iterator, function () {}];
	function f(v) { var n = 0; if (v == null) n += 1; if (v != null) n += 2; if (v === null) n += 4; if (v !== null) n += 8;
		var x = v * 1; if (x == null) n += 16; var c = "const" + "ant"; var d = 1.25; var e = -0; var g = 1e300;
		return n + "/" + c + "/" + (d + e + g); }
	var out = [];
	for (var k = 0; k < 20; k++) for (var i = 0; i < vals.length; i++) { try { out.push(f(vals[i])) } catch (e) { out.push(e.name) } }
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineTypedReads reads the elements of typed arrays of every
// kind, in and out of their length, of views detached and resized, at
// sites that met typed arrays before their code was made: the
// interpreter's answers.
func TestBaselineTypedReads(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `var kinds = [Int8Array, Uint8Array, Uint8ClampedArray, Int16Array, Uint16Array, Int32Array, Uint32Array, Float32Array, Float64Array, BigInt64Array];
	var arrs = kinds.map(function (K) { var a = new K(6); for (var i = 0; i < 6; i++) a[i] = K === BigInt64Array ? BigInt(i * 7 - 9) : (i * 77.25 - 150); return a; });
	arrs[8][5] = NaN; arrs[7][4] = -0;
	var rab = new ArrayBuffer(16, {maxByteLength: 32}); var tracking = new Uint8Array(rab); tracking[3] = 9;
	var det = new Float64Array(4); det[1] = 2.5;
	function f(a, i) { return String(a[i]) }
	var out = [];
	for (var k = 0; k < 20; k++) for (var j = 0; j < arrs.length; j++) for (var i = -1; i < 8; i++) out.push(f(arrs[j], i));
	for (var k = 0; k < 20; k++) { if (k == 10) rab.resize(2); out.push(f(tracking, 3), f(det, 1)); if (k == 15) det.buffer.transfer(); }
	out.push(f([1, 2], 1), f("str", 1), f({1: "o"}, 1));
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineSetIndex stores values of every kind to the elements of
// arrays -- in range, holes, past the end, frozen, a literal's shared
// elements, mapped arguments -- to typed arrays and to objects, in
// baseline code made at the budget point: the interpreter's answers.
func TestBaselineSetIndex(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `function lit() { return [1, 2, 3, 4] }
	function f(o, i, v) { try { o[i] = v; return String(o[i]) + "/" + o.length } catch (e) { return e.name } }
	function args(a, b) { return arguments }
	var vals = [1.5, NaN, "s", null, {}, undefined];
	var out = [];
	for (var k = 0; k < 30; k++) {
		var holey = [1, , 3]; var fr = Object.freeze([1, 2]); var l = lit(); var ta = new Int16Array(3);
		var targets = [[0, 0, 0], holey, fr, l, args(1, 2), ta, {length: 2}, "str"];
		for (var t = 0; t < targets.length; t++) for (var i of [0, 1, 2, 5, -1, 1.5]) out.push(f(targets[t], i, vals[(k + t + i) % vals.length]));
		out.push(lit()[0]);
	}
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineIndexImmediates reads and stores elements at constant
// indexes (get_index_imm, set_index_imm) of arrays -- in range, holes,
// at the length and past it, frozen, a literal's shared elements, mapped
// arguments -- of typed arrays of several kinds and BigInts, and of
// objects and strings, in baseline code made at the budget point: the
// interpreter's answers.
func TestBaselineIndexImmediates(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `function lit() { return [1, 2, 3, 4] }
	function args(a, b) { return arguments }
	function get(o) { return String(o[0]) + String(o[2]) + String(o[3]) }
	function set(o, v) { try { o[2] = v; o[3] = v; return get(o) + "/" + o.length } catch (e) { return e.name } }
	var vals = [1.5, NaN, "s", null, {}, undefined, -0, 300, 3n];
	var out = [];
	for (var k = 0; k < 30; k++) {
		var targets = [[0, 0, 0, 0], [1, , 3], [1, 2], [1, 2, 3], Object.freeze([1, 2, 3, 4]), lit(), args(1, 2), args(1, 2, 3, 4),
			new Int16Array(4), new Float64Array(4), new Uint8Array(2), new BigInt64Array(4), {length: 2}, "string"];
		for (var t = 0; t < targets.length; t++) { out.push(get(targets[t]), set(targets[t], vals[(k + t) % vals.length])) }
		out.push(lit()[2]);
	}
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineLoopHeads runs loops whose numeric instructions read slots
// that hold strings, BigInts and objects at the loop's head -- a slot the
// body writes before it reads, a site that met no number -- in baseline
// code made at the budget point: the interpreter's answers.
func TestBaselineLoopHeads(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `function strs(n) { var s = "", t; for (var j = 0; j < n; j++) { s += "x"; t = (j % 10 + 0.1).toFixed(1); s += t } return s.length + t }
	function bigs(n) { var v = 0n; for (var j = 0; j < n; j++) { v += 3n } return String(v) }
	function mixed(n) { var x = 0, out = 0; for (var j = 0; j < n; j++) { x = j < n / 2 ? j * 1.5 : "q" + j; out += x } return String(out).length }
	var out = [];
	for (var k = 0; k < 40; k++) out.push(strs(k * 3), bigs(k * 5), mixed(k * 4));
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineTypedStores stores numbers in and out of every kind's range,
// NaN, the infinities, -0, fractions and what is no number to typed arrays
// of every kind, one kind at a site and several, in range and past it, to
// views detached and shrunk, in baseline code made at the budget point:
// the interpreter's answers.
func TestBaselineTypedStores(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `var kinds = [Int8Array, Uint8Array, Uint8ClampedArray, Int16Array, Uint16Array, Int32Array, Uint32Array, Float32Array, Float64Array];
	var vals = [0, -0, 1, -1, 1.5, -1.5, 127.9, 128, 255, 256, -129, 32768, 65536, 2147483648, 4294967297, -4294967297, 1e15, 9.3e18, 1e20, NaN, Infinity, -Infinity, 0.1, 3.4e39, "9", null];
	function one(a, i, v) { a[i] = v; return a[i] }
	function many(a, i, v) { a[i] = v; return a[i] }
	var out = [];
	for (var k = 0; k < kinds.length; k++) {
		var a = new kinds[k](4);
		for (var r = 0; r < 12; r++) for (var j = 0; j < vals.length; j++) { out.push(String(one(a, j % 5, vals[j]))) }
	}
	for (var r = 0; r < 12; r++) for (var k = 0; k < kinds.length; k++) { var a = new kinds[k](3); for (var j = 0; j < vals.length; j++) out.push(String(many(a, j % 4, vals[j]))) }
	var rab = new ArrayBuffer(8, {maxByteLength: 16}); var tr = new Uint8Array(rab); var det = new Float32Array(2);
	for (var r = 0; r < 20; r++) { if (r == 10) rab.resize(2); if (r == 15) det.buffer.transfer(); out.push(String(one(tr, 5, r)), String(one(det, 1, r + 0.5))) }
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineBackground compiles the baseline code in the background,
// in batches the workers place and a later check installs, with the
// collector idle and as while it marks: the interpreter's answers, and
// code installed. Each compile is waited for as it is handed over (the
// test config's bgDone) and, on a second pass, not.
func TestBaselineBackground(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `function P(x) { this.x = x; this.y = x * 2 } P.prototype.m = function () { return this.x + this.y };
	function Q(x) { this.x = x } Q.prototype = Object.create(P.prototype);
	function f(o, i) { var a = new Uint8Array(4); a[i & 3] = i; return (o.m() | 0) + a[i & 3] + (i >>> 1) }
	var out = [];
	for (var k = 0; k < 400; k++) out.push(f(k % 3 ? new P(k) : new Q(k), k));
	out.join(",")`
	want := nativeRunSrc(t, src, false)
	for _, wait := range []bool{true, false} {
		for _, marking := range []bool{false, true} {
			nativeMarking(t, marking)
			setTestSwitch(t, func(c *testConfig) { c.jit.bgDone = wait })
			fn := compileForTest(t, src)
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			r.SetJITBackground(true)
			v, err := r.Run(fn)
			if err != nil {
				t.Fatalf("background (wait %v, marking %v): %v", wait, marking, err)
			}
			if got := r.strGo(v.String()); got != want {
				t.Errorf("background (wait %v, marking %v) differs from the interpreter", wait, marking)
			}
			if wait {
				if n, _, _, _, _ := r.jitBLStats(); n == 0 || r.jit.blBgCompiles == 0 {
					t.Errorf("background (marking %v): %d compiles, %d in the background", marking, n, r.jit.blBgCompiles)
				}
			}
			r.Close()
		}
	}
	nativeMarking(t, false)
}

// TestBaselineObjectRegister reads and writes properties of one object
// several times in a block -- which the code holds in a register from its
// first check -- of receivers that turn out primitives, objects whose
// register is overwritten in the block, and getters and setters that run
// code, in baseline code made at the budget point, with the collector idle
// and as while it marks: the interpreter's answers.
func TestBaselineObjectRegister(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `function P(x) { this.x = x; this.y = x + 1 }
	var g = { get x() { return 7 }, set y(v) { this.z = v }, y: 0 };
	function f(o, p) { var a = o.x; o.y = a + 1; var b = o.y; o = p; var c = o.x; o.x = c + b; return a + "/" + b + "/" + c + "/" + o.x; }
	function m(o) { var a = o.x; var s = o.toString; return a + typeof s; }
	var vals = [new P(1), new P(2), {x: 3, y: 4}, g, 5, "str", true];
	var out = [];
	for (var k = 0; k < 40; k++) for (var i = 0; i < vals.length; i++) {
		try { out.push(f(vals[i], vals[(i + k) % vals.length])) } catch (e) { out.push(e.name) }
		try { out.push(m(vals[i])) } catch (e) { out.push(e.name) }
	}
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineMegamorphic reads properties, own and inherited, at sites
// that met so many shapes they gave up their own entries, by the realm's
// shared cache, in baseline code made at the budget point -- with
// prototypes that change and properties deleted between -- with the
// collector idle and as while it marks: the interpreter's answers.
func TestBaselineMegamorphic(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `var protos = [{k: 1}, {k: 2, m: function () { return 3 }}];
	var objs = [];
	for (var i = 0; i < 40; i++) { var o = Object.create(protos[i % 2]); o["p" + i] = i; o.x = i * 2; if (i % 3) o.k = -i; objs.push(o) }
	function f(o) { return o.x + "/" + o.k + "/" + (o.m ? o.m() : "-") }
	var out = [];
	for (var r = 0; r < 30; r++) {
		if (r == 15) protos[0].k = 100;
		if (r == 20) delete protos[1].m;
		if (r == 25) protos[0].m = function () { return 9 };
		for (var i = 0; i < objs.length; i++) out.push(f(objs[i]));
	}
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineMegamorphicIndexed reads own properties of objects with
// more properties than a table is scanned for (an index), of many shapes,
// with properties deleted and added between, at sites that met them all,
// in baseline code made at the budget point, with the collector idle and
// as while it marks: the interpreter's answers.
func TestBaselineMegamorphicIndexed(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `var objs = [];
	for (var i = 0; i < 30; i++) { var o = {}; for (var j = 0; j < 12 + i % 5; j++) o["f" + ((j * 7 + i) % 17)] = j; o.kind = i; o.pos = i * 3; objs.push(o) }
	function f(o) { return o.kind + "/" + o.pos + "/" + o.f3 + "/" + o.missing }
	var out = [];
	for (var r = 0; r < 30; r++) {
		if (r == 10) delete objs[3].pos;
		if (r == 15) objs[4].missing = "here";
		if (r == 20) delete objs[5].kind;
		for (var i = 0; i < objs.length; i++) out.push(f(objs[i]));
	}
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineMegamorphicWrites writes own properties -- writable, read
// only, accessors, of indexed tables and scanned ones -- of objects of many
// shapes at one site, in baseline code made at the budget point, with the
// collector idle and as while it marks: the interpreter's answers.
func TestBaselineMegamorphicWrites(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `"use strict";
	var objs = [];
	for (var i = 0; i < 30; i++) { var o = {}; for (var j = 0; j < (i % 2 ? 12 : 3); j++) o["g" + ((j * 5 + i) % 13)] = j; o.v = i; objs.push(o) }
	Object.defineProperty(objs[3], "v", {value: 3, writable: false});
	Object.defineProperty(objs[4], "v", {get() { return 44 }, set(x) { this.w = x }});
	function set(o, x) { try { o.v = x; return o.v } catch (e) { return e.name } }
	var out = [];
	for (var r = 0; r < 30; r++) { if (r == 12) delete objs[6].v; for (var i = 0; i < objs.length; i++) out.push(set(objs[i], r * 100 + i)) }
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineMegamorphicAdditions adds properties to fresh objects of
// many shapes at one site -- objects under prototypes that change, made
// non-extensible, with setters up the chain -- by the realm's cache of
// additions, in baseline code made at the budget point, with the
// collector idle and as while it marks: the interpreter's answers.
func TestBaselineMegamorphicAdditions(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `"use strict";
	var protos = [{}, {a: 1}, Object.create({b: 2})];
	function make(i) { var o = Object.create(protos[i % 3]); for (var j = 0; j < i % 6; j++) o["h" + j] = j; return o }
	function add(o, v) { try { o.tag = v; return o.tag } catch (e) { return e.name } }
	var out = [];
	for (var r = 0; r < 40; r++) {
		if (r == 20) Object.defineProperty(protos[1], "tag", {set(v) { this.seen = v }, get() { return "proto" }, configurable: true});
		if (r == 30) Object.defineProperty(protos[2], "tag", {value: 1, writable: false, configurable: true});
		for (var i = 0; i < 24; i++) { var o = make(i); if (i == 7) Object.preventExtensions(o); out.push(add(o, r * 100 + i)) }
	}
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselinePrimitiveMethods calls methods of strings and numbers --
// String.prototype's and Number.prototype's, replaced and added between,
// on receivers that turn objects, null and booleans -- in baseline code
// made at the budget point, with the collector idle and as while it
// marks: the interpreter's answers.
func TestBaselinePrimitiveMethods(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `var vals = ["abc", "", 12.5, -3, {toFixed: function () { return "obj" }, slice: function () { return "o" }}, true];
	function f(v) { try { return v.toString() + "|" + (typeof v === "number" ? v.toFixed(1) : String(v).slice(1)) } catch (e) { return e.name } }
	function g(v) { try { return v.slice(1) } catch (e) { return e.name } }
	var out = [];
	for (var r = 0; r < 60; r++) {
		if (r == 30) String.prototype.slice = function () { return "patched" };
		if (r == 40) Number.prototype.toFixed = function () { return "nf" };
		for (var i = 0; i < vals.length; i++) out.push(f(vals[i]), g(vals[i]));
	}
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineStringEquality compares strings, flat and ropes, short and
// past the length the code compares itself, equal and not, == and ===, in
// baseline code made at the budget point: the interpreter's answers.
func TestBaselineStringEquality(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `var long = "x".repeat(2000);
	var strs = ["", "a", "ab", "abcdefgh", "abcdefghi", "abcdefgh" + "i", "héllo", "h\u00e9llo", long, long.slice(0, 1999) + "x", "abc".concat("d"), 1, null];
	function f(a, b) { var n = 0; if (a == b) n += 1; if (a === b) n += 2; if (a != b) n += 4; if (a !== b) n += 8; return n }
	var out = [];
	for (var k = 0; k < 12; k++) for (var i = 0; i < strs.length; i++) for (var j = 0; j < strs.length; j++) out.push(f(strs[i], String(strs[j]).length >= 0 && typeof strs[j] === "string" ? strs[j].slice(0) + "" : strs[j]));
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineDivision divides and negates numbers -- by zero, -0, NaN,
// the infinities, fractions -- and what is no number, in baseline code made at
// the budget point: the interpreter's answers.
func TestBaselineDivision(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `var vals = [0, -0, 1, -1, 3, 0.5, 1e308, NaN, Infinity, -Infinity, "6", null, 2n];
	function f(a, b) { try { return String(a / b) + "," + String(-a) + "," + String(1 / -a) } catch (e) { return e.name } }
	var out = [];
	for (var k = 0; k < 5; k++) for (var i = 0; i < vals.length; i++) for (var j = 0; j < vals.length; j++) out.push(f(vals[i], vals[j]));
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineTypeof jumps on typeof x === every type's name and its
// negation, over values of every type -- functions, classes, proxies,
// bound functions, null, document.all-free objects -- and reads a binding
// in its temporal dead zone, in baseline code made at the budget point:
// the interpreter's answers.
func TestBaselineTypeof(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `var vals = [undefined, null, true, false, 0, 1.5, NaN, "", "s", Symbol("q"), 1n, {}, [], function () {}, class {}, (function () {}).bind(null), new Proxy({}, {}), new Proxy(function () {}, {}), Object.create(null)];
	function f(v) { var n = 0;
		if (typeof v === "undefined") n |= 1; if (typeof v === "object") n |= 2; if (typeof v === "boolean") n |= 4; if (typeof v === "number") n |= 8;
		if (typeof v === "string") n |= 16; if (typeof v === "symbol") n |= 32; if (typeof v === "bigint") n |= 64; if (typeof v === "function") n |= 128;
		if (typeof v !== "object") n |= 256; if (typeof v !== "function") n |= 512; return n }
	function tdz() { try { typeof z === "number"; let z = 1; return "no" } catch (e) { return e.name } }
	var out = [];
	for (var k = 0; k < 20; k++) { for (var i = 0; i < vals.length; i++) out.push(f(vals[i])); out.push(tdz()) }
	out.join(",")`
	baselineSameMarking(t, src)
}

// TestBaselineFlush has the cache's flush let go of baseline code its
// function did not use between two looks -- its frames go on in the
// interpreter -- and keep the code of a function that ran between them,
// or that a loop kept running in without returning; the function let go
// of is given code again once hot again, its answers the same.
func TestBaselineFlush(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	setEpoch := jitFlushForTest(t)
	baselineTierForTest(t)
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `
		function f(n) { var s = 0; for (var i = 0; i < n; i++) s = (s + i * 3) | 0; return s }
		function g(n) { var s = 0; for (var i = 0; i < n; i++) s += i & 7; return s }`)); err != nil {
		t.Fatal(err)
	}
	run := func(src string, want float64) {
		t.Helper()
		v, err := r.Run(compileForTest(t, src))
		if err != nil || v.Number() != want {
			t.Fatalf("%s: %v, %v, want %v", src, v, err, want)
		}
	}
	for i := 0; i < 200; i++ {
		run(`f(50)`, 3675)
		run(`g(50)`, 169)
	}
	f, g := jitGlobalClosure(r, "f"), jitGlobalClosure(r, "g")
	if f.jitBL == nil || g.jitBL == nil {
		t.Fatal("no baseline code made")
	}
	s := r.jit
	held := s.blBytes
	setEpoch(1000 + jitFlushAge)
	s.flush()
	// g used between the looks; f not.
	run(`g(50)`, 169)
	setEpoch(1000 + 2*jitFlushAge)
	s.flush()
	if f.jitBL != nil || f.jitBLMap != 0 {
		t.Fatal("f's unused baseline code was not flushed")
	}
	if g.jitBL == nil {
		t.Fatal("g's baseline code, used, was flushed")
	}
	if s.blBytes >= held {
		t.Fatalf("the baseline code holds %d bytes, %d before the flush", s.blBytes, held)
	}
	for i := 0; i < 200; i++ {
		run(`f(50)`, 3675)
	}
	if f.jitBL == nil {
		t.Fatal("f was not given baseline code again once hot again")
	}
	// A loop that runs on without returning marks its code used at its
	// spent budgets.
	run(`g(3e6)`, 10500000)
	setEpoch(1000 + 3*jitFlushAge)
	s.flush()
	setEpoch(1000 + 4*jitFlushAge)
	run(`g(3e6)`, 10500000)
	s.flush()
	if g.jitBL == nil {
		t.Fatal("g's baseline code, run in a long loop between the looks, was flushed")
	}
}

// TestBaselineBudget gives a runtime's JIT a budget whose baseline bound
// (blBudget) half of its functions' baseline code fills: once that code
// has aged, the least recently used of it goes to make room for the other
// half's, the baseline code holds no more than its bound, and every answer
// is the interpreter's.
func TestBaselineBudget(t *testing.T) {
	t.Parallel()
	baselineBudget(t, false)
}

// TestBaselineBudgetBackground is TestBaselineBudget with the baseline
// code compiled in the background, each batch waited for as it is handed
// over (the test config's bgDone), so that every install is the drain's
// (jitBLDrain): it makes room within the baseline tier's bound as the
// compiles on the spot do (blMakeRoom). It had asked the optimizing tier's
// room (makeRoom), which does not count the baseline code: the tier's code
// grew past its bound, and room was made for it by reclaiming the
// optimizing tier's code, none of which the install then took.
func TestBaselineBudgetBackground(t *testing.T) {
	t.Parallel()
	baselineBudget(t, true)
}

func baselineBudget(t *testing.T, background bool) {
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	setEpoch := jitFlushForTest(t)
	jitNoFlushForTest(t)
	baselineTierForTest(t)
	var defs strings.Builder
	for i := range 300 {
		fmt.Fprintf(&defs, "function f%d(n) { var s = %d; for (var i = 0; i < n; i++) { s = (s * 31 + i) | 0; if (s & 1) s ^= %d } return s }\n", i, i, i*7)
	}
	phase := func(from int) string {
		return fmt.Sprintf("var out = []; for (var k = 0; k < 40; k++) for (var j = %d; j < %d; j++) out.push(globalThis['f' + j](20 + k)); out.join()", from, from+150)
	}
	want := []string{nativeRunSrc(t, defs.String()+phase(0), true), nativeRunSrc(t, defs.String()+phase(150), true)}
	if background {
		setTestSwitch(t, func(c *testConfig) { c.jit.bgDone = true })
	}
	r := newTestRuntime(t, Config{JIT: true, JITMemoryLimit: 128 << 10}.withNative(true))
	defer r.Close()
	r.SetJITBackground(background)
	if _, err := r.Run(compileForTest(t, defs.String())); err != nil {
		t.Fatal(err)
	}
	s := r.jit
	compiles := 0
	for i, from := range []int{0, 150} {
		v, err := r.Run(compileForTest(t, phase(from)))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.strGo(v.String()); got != want[i] {
			t.Fatalf("phase %d: answers differ:\n%s\nwant\n%s", i, got, want[i])
		}
		if s.blBytes > s.blBudget() {
			t.Fatalf("phase %d: the baseline code holds %d bytes past its bound of %d", i, s.blBytes, s.blBudget())
		}
		if i == 0 {
			compiles = s.blCompiles
			if len(s.blCodes) >= 150 {
				countFatalf(t, "the first half's code, %d templates', fits the budget", len(s.blCodes))
			}
			// The first half's code aged.
			setEpoch(1000 + 10*jitCodeAge)
		}
	}
	if s.blCompiles <= compiles+len(s.blCodes)/2 {
		countFatalf(t, "%d compiles after %d, %d templates holding code: the first half's not reclaimed", s.blCompiles, compiles, len(s.blCodes))
	}
	if background && s.blBgCompiles == 0 {
		countFatalf(t, "no baseline code installed from the background")
	}
}

// TestBaselineDocumentAll runs typeof, == null and === null of an object
// with [[IsHTMLDDA]] (Annex B's document.all), whose typeof is
// "undefined" and which == null, beside other values, in baseline code
// made at the budget point, idle and marking: the interpreter's answers.
// typeof x === "undefined" had answered false of it.
func TestBaselineDocumentAll(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	src := `var vals = [dda, undefined, null, {}, 1, "s", function () {}];
	function f(v) { var n = 0;
		if (typeof v === "undefined") n |= 1; if (typeof v !== "undefined") n |= 2; if (typeof v === "object") n |= 4; if (typeof v === "function") n |= 8;
		if (v == null) n |= 16; if (v != null) n |= 32; if (v === null) n |= 64; if (v === undefined) n |= 128; return n }
	var out = [];
	for (var k = 0; k < 40; k++) for (var i = 0; i < vals.length; i++) out.push(f(vals[i]));
	out.join(",")`
	run := func(cfg Config) string {
		r := newTestRuntime(t, cfg)
		defer r.Close()
		dda := r.NewObject()
		r.MarkHTMLDDA(dda)
		r.objSetOwnRaw(r.global, r.atoms.intern("dda"), Obj(dda), propDefault)
		v, err := r.Run(compileForTest(t, src))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.JIT {
			if n, _, _, _, _ := r.jitBLStats(); n == 0 {
				t.Error("no baseline code made")
			}
		}
		return r.strGo(v.String())
	}
	want := run(nativeConfig(true))
	baselineTierForTest(t)
	for _, marking := range []bool{false, true} {
		nativeMarking(t, marking)
		if got := run(Config{JIT: true}.withNative(true)); got != want {
			t.Errorf("baseline (marking %v): %s, want %s", marking, got, want)
		}
	}
	nativeMarking(t, false)
}

// TestBaselineBigInts runs BigInt operators -- arithmetic, compares,
// bitwise operators, shifts, division and remainder -- and BigInt64Array's
// and BigUint64Array's element reads and writes in baseline code made at
// the budget point, after the sites met BigInts of the int64 range: of
// that range, of the one past it, BigInts on the heap, a division by zero
// and by -1, shifts by counts past 63 and negative ones, a BigInt beside
// a number, idle and marking, with the optimizing tier off (the code
// making all it can) and on (the code making only what marks nothing
// new). The interpreter's answers.
func TestBaselineBigInts(t *testing.T) {
	t.Parallel()
	src := `function ar(a, b) { return [a + b, a - b, a * b, a & b, a | b, a ^ b].join() }
	function sh(a, n) { return [a << n, a >> n].join() }
	function dv(a, b) { try { return [a / b, a % b].join() } catch (e) { return e.name } }
	function cm(a, b) { var s = ""; if (a < b) s += "<"; if (a <= b) s += "l"; if (a > b) s += ">"; if (a >= b) s += "g"; return s }
	function rd(t, i) { return t[i] + t[0] }
	function wr(t, i, v) { t[i] = v; t[1] = v; return t[i] }
	var i64 = new BigInt64Array(4), u64 = new BigUint64Array(4);
	var out = [];
	for (var k = 0; k < 60; k++) {
		var x = BigInt(k * 1000003 - 30000000), y = BigInt(k % 7 + 1);
		out.push(ar(x, y), sh(x, y), dv(x, y), cm(x, y), cm(y, x));
		out.push(wr(i64, k & 3, x), rd(i64, k & 3), wr(u64, k & 3, y), rd(u64, k & 3));
	}
	var M = 2n ** 63n, edges = [0n, 1n, -1n, M - 1n, -M, M, M + 5n, 2n ** 64n - 1n, -(2n ** 64n) + 1n, 2n ** 64n, 2n ** 100n, -(2n ** 70n)];
	for (var a of edges) for (var b of edges) {
		out.push(ar(a, b), dv(a, b), cm(a, b));
		try { wr(i64, 2, a); wr(u64, 3, a) } catch (e) { out.push(e.name) }
		out.push(rd(i64, 2), rd(u64, 3));
	}
	for (var a of edges) for (var n of [0n, 1n, 13n, 62n, 63n, 64n, 70n, -1n, -64n]) { try { out.push(sh(a, n)) } catch (e) { out.push(e.name) } }
	for (var v of [1, 1.5, "1", 1n]) { try { out.push(ar(5n, v)) } catch (e) { out.push(e.name) } try { out.push(cm(5n, v)) } catch (e) { out.push(e.name) } }
	try { out.push(wr(i64, 0, 1)) } catch (e) { out.push(e.name) }
	out.join(",")`
	for _, optimizing := range []bool{false, true} {
		t.Run(fmt.Sprint("optimizing=", optimizing), func(t *testing.T) {
			t.Parallel()
			setTestSwitch(t, func(c *testConfig) {
				c.jit.baselineOnly, c.jit.baselineTier = !optimizing, true
			})
			baselineSameMarking(t, src)
		})
	}
}

// TestBaselineExitSlot checks the baseline table's slot the code leaves
// an instruction to Go through (blSlotExit): the feedback table's exit
// stub's, whose slot it shares.
func TestBaselineExitSlot(t *testing.T) {
	t.Parallel()
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	bl := (*[blSlotExit + 1]uintptr)(nativePtr(&nativeBaselineTable))
	fb := (*[blSlotExit + 1]uintptr)(nativePtr(&nativeFeedback.addr))
	if bl[blSlotExit] == 0 || bl[blSlotExit] != fb[blSlotExit] {
		t.Fatalf("the baseline table's slot %d is %#x, the feedback table's %#x", blSlotExit, bl[blSlotExit], fb[blSlotExit])
	}
}

// TestBaselineStaleSites has baseline code made at the budget point of
// sites that met numbers alone, and of BigInt sites that met BigInts of
// the int64 range alone, meet strings, BigInts and objects, and BigInts
// past 2^64, from then on: the stale sites' generic paths, in the code,
// and their handlers -- each answer the interpreter's, idle and marking.
func TestBaselineStaleSites(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `function f(a, b) { var s = a + b; if (a < b) s = s + a; return s }
	function g(a, b) { return [a + b, a - b, a * b, a & b, a | b, a ^ b, a << 3n, a >> 3n, a / b, a % b].join() }
	var out = [], k;
	for (k = 0; k < 200; k++) out.push(f(k, 2), g(BigInt(k) - 100n, BigInt(k % 5 + 1)));
	for (k = 0; k < 2000; k++) { var v = k % 3 == 0 ? "x" + k : k % 3 == 1 ? BigInt(k) : {valueOf: function () { return 7 }}; out.push(f(v, k % 3 == 1 ? 1n : 2)) }
	for (k = 0; k < 2000; k++) { try { out.push(g(2n ** BigInt(k % 200) - BigInt(k), k % 7 == 0 ? 0n : BigInt(k % 9 + 1) * 2n ** 70n)) } catch (e) { out.push(e.name) } }
	for (k = 0; k < 200; k++) out.push(f(k, 2), g(BigInt(k) - 100n, BigInt(k % 5 + 1)));
	out.length + ":" + out.slice(-50).join() + out.slice(2200, 2300).join()`
	for _, optimizing := range []bool{false, true} {
		t.Run(fmt.Sprint("optimizing=", optimizing), func(t *testing.T) {
			t.Parallel()
			setTestSwitch(t, func(c *testConfig) {
				c.jit.baselineOnly, c.jit.baselineTier = !optimizing, true
			})
			baselineSameMarking(t, src)
		})
	}
}

// TestBaselineSitesBeforeTheirLoop runs functions made baseline code in
// their first loop, by its budget, whose second loop's sites had not run
// then: their code holds those sites' results as numbers, and the sites
// then meet strings, objects whose valueOf writes what the function
// captured, and BigInts, one kind for each function and all three in
// turn for the last. An entry whose block holds a slot that is then no
// number runs the instruction by its handler, the rest of the block
// after it, and the block after is the code's again. Idle, marking and
// under the stress of misses: the interpreter's answers, and the entries'
// failures counted.
func TestBaselineSitesBeforeTheirLoop(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	body := `var i, s = 0, t = 0, u = 0, v = 0, w;
		for (i = 0; i < n; i++) s = s + i * 2;
		for (i = 0; i < 6; i++) {
			u = x + y; w = u; v = v + 1;
			if (u < y) t = t + 1; else t = t - 1;
			u = u + u - y; t = t + v;
			if (i > 3) { x = i; y = i + 1 }
		}
		return String(s) + "/" + String(t) + "/" + String(u) + "/" + String(w) + "/" + String(v)`
	src := `var seen = 0;
	function obj(k) { return {valueOf: function () { seen += k; return k }} }
	function fs(n, x, y) {` + body + `}
	function fo(n, x, y) {` + body + `}
	function fb(n, x, y) {` + body + `}
	function fa(n, x, y) {` + body + `}
	var out = [];
	out.push(fs(3000, "a", "b"), fs(10, "c", 1), fs(10, 1, 2));
	out.push(fo(3000, obj(3), obj(5)), fo(10, obj(7), 2), fo(10, 1, 2));
	out.push(fb(3000, 2n, 3n), fb(10, 5n, 1n), fb(10, 1, 2));
	out.push(fa(3000, 1, 2), fa(10, "a", "b"), fa(10, obj(2), 9), fa(10, 4n, 6n), fa(10, 1.5, 2));
	out.push(seen); out.join(",")`
	t.Run("same", func(t *testing.T) {
		t.Parallel()
		baselineSameMarking(t, src)
	})
	t.Run("counted", func(t *testing.T) {
		t.Parallel()
		setTestSwitch(t, func(c *testConfig) { c.jit.blCount = true })
		got, r := baselineRunSrc(t, src)
		defer r.Close()
		if want := nativeRunSrc(t, src, false); got != want {
			t.Fatalf("baseline differs from the interpreter:\n%s\nwant\n%s", got, want)
		}
		if r.jit.blEntryFails == 0 {
			t.Errorf("no entry met a slot that was no number")
		}
	})
	for _, n := range []int32{1, 2, 7} {
		t.Run(fmt.Sprint("stress=", n), func(t *testing.T) {
			t.Parallel()
			setTestSwitch(t, func(c *testConfig) { c.jit.blStress = n })
			baselineSameMarking(t, src)
		})
	}
}

// TestBaselineTypedElements reads and writes typed arrays' elements of
// every number kind at sites that met one kind alone by the budget point
// -- read and written in line -- then other kinds, indexes past the
// length, values that are no numbers, and a detached buffer, idle and
// marking: the interpreter's answers.
func TestBaselineTypedElements(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	kinds := []string{"Float64Array", "Float32Array", "Int32Array", "Uint32Array", "Int16Array", "Uint16Array", "Int8Array", "Uint8Array", "Uint8ClampedArray"}
	var src strings.Builder
	src.WriteString("var kinds = [" + strings.Join(kinds, ", ") + "], fs = [];\n")
	for range kinds {
		// A function of its own for each kind: a site of its own.
		src.WriteString("fs.push(function (t, i, v) { t[i] = v; t[i + 1] = -v; return t[i] + t[i + 1] * 0.5 + t[0] });\n")
	}
	src.WriteString(`var out = [];
	for (var n = 0; n < kinds.length; n++) {
		var K = kinds[n], f = fs[n], a = new K(8);
		for (var k = 0; k < 60; k++) out.push(f(a, k & 3, k * 37.75 - 1000));
		for (var L of kinds) { var b = new L(4); for (var v of [1.5, 2.5, -1, 254.5, 255.5, 300, 70000, 2 ** 40, 2 ** 70, NaN, -0, "7", undefined]) { try { out.push(f(b, 1, v)) } catch (e) { out.push(e.name) } try { out.push(f(b, 3, v)) } catch (e) { out.push(e.name) } } }
		var d = new K(new ArrayBuffer(64)); f(d, 0, 1); try { d.buffer.transfer(); out.push(f(d, 0, 2)) } catch (e) { out.push(e.name) }
		out.push(f([1, 2, 3], 0, 5), f({}, 0, 5));
	}
	out.join(",")`)
	baselineSameMarking(t, src.String())
}

// TestBaselineBigIntBlocks runs a modular exponentiation of heap BigInts
// in baseline code, its products and remainders by Go's operators called
// from the code: a remainder (RBin, whose X is its operator, not the
// arithmetic's marks of blocks to give back) had given back its
// operands' blocks, which the next results were made in.
func TestBaselineBigIntBlocks(t *testing.T) {
	t.Parallel()
	baselineTierForTest(t)
	src := `function f(n) { var m = (1n << 521n) - 1n, b = (m >> 3n) + 5n + BigInt(n), r = 1n, e; for (e = 0xc0ffee1234567891n; e > 0n; e >>= 1n) { if (e & 1n) r = r * b % m; b = b * b % m } return String(r % 1000000007n) }
	var o = []; for (var i = 0; i < 16; i++) o.push(f(i & 3)); o.join()`
	baselineSameMarking(t, src)
}

// TestBaselineBatch checks the default batch (jitBLBatch, 1,024
// instructions): a template due its baseline code waits in the queue,
// counted each time it is due, and is compiled with its batch once the
// batch is full -- a small program's template, due a few times, not at
// all.
func TestBaselineBatch(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 {
		t.Skip("no baseline code in this build")
	}
	baselineTierForTest(t)
	setTestSwitch(t, func(c *testConfig) { c.jit.blBatch = 0 })
	small := `function f(a, b) { return a + b; }
	var s = 0;
	for (var i = 0; i < 300; i++) s = f(s, i);
	String(s)`
	if _, r := baselineRunSrc(t, small); r.jit.blQueued == 0 {
		t.Errorf("a small program's template not queued")
	} else if n, _, _, _, _ := r.jitBLStats(); n != 0 {
		t.Errorf("a small program's template compiled before its batch of %d was full: %d compiles", jitBLBatch, n)
	}
	long := `function f(a, b) { return a + b; }
	var s = 0;
	for (var i = 0; i < 200000; i++) s = f(s, i) | 0;
	String(s)`
	if _, r := baselineRunSrc(t, long); r.jit.blQueued >= jitBLBatch {
		t.Errorf("the queue holds %d instructions, past its batch of %d", r.jit.blQueued, jitBLBatch)
	} else if n, _, _, _, _ := r.jitBLStats(); n == 0 {
		t.Errorf("a template due again and again not compiled")
	}
}

// TestBaselineDeadTemplatesCollected checks that the baseline tier holds
// no template of a program run and done, and the program's code for as
// long as the program: a Program run again makes its closures anew, which
// are given the code its first run made, compiling nothing, and the last
// run's are collected; once the program is dropped, its functions' code
// is given back as the tier next looks (blDropDead), not kept until it
// ages out.
func TestBaselineDeadTemplatesCollected(t *testing.T) {
	// Serial: forces collections (runtime.GC), each a cycle over the
	// whole process's heap, which beside the parallel tests scans
	// theirs too and stalls them.
	baselineForTest(t, false)
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	defer r.Close()
	fn := compileForTest(t, `function f(n) { var s = 0; for (var i = 0; i < n; i++) s += i; return s } f(100)`)
	cc := func() *closureCode {
		f, _ := r.GetProp(Obj(r.Global()), r.Intern("f"))
		return r.objFn(f.Object()).closure.closureCode
	}
	if _, err := r.Run(fn); err != nil {
		t.Fatal(err)
	}
	first := cc()
	if first.jitBL == nil {
		t.Fatal("no baseline code made")
	}
	code := first.jitBL
	w := weak.Make(first)
	first = nil
	compiles := r.jit.blCompiles
	for range 3 {
		if _, err := r.Run(fn); err != nil {
			t.Fatal(err)
		}
	}
	last := cc().jitBL
	if last != code {
		t.Fatal("the last run's f was not given the first run's code")
	}
	if n := r.jit.blCompiles - compiles; n != 0 {
		t.Errorf("the runs after the first compiled %d templates, want none", n)
	}
	r.heap.CollectMajor()
	for range 4 {
		runtime.GC()
	}
	if w.Value() != nil {
		t.Fatal("the first run's template is kept alive")
	}
	r.jit.blVictims(nil, r.jit.epoch())
	held := 0
	for _, u := range r.jit.blCodes {
		held += u.b.bytes + 4*len(u.b.pcmap)
	}
	if want := last.bytes + 4*len(last.pcmap); held < want || r.jit.blBytes != held {
		t.Errorf("the tier holds %d bytes of code, %d counted, want f's %d among them", held, r.jit.blBytes, want)
	}
	// The program dropped: its functions' code given back.
	fn, last, code = nil, nil, nil
	if _, err := r.Run(compileForTest(t, `f = null`)); err != nil {
		t.Fatal(err)
	}
	r.heap.CollectMajor()
	for range 4 {
		runtime.GC()
	}
	r.jit.blVictims(nil, r.jit.epoch())
	if n := len(r.jit.blCodes); n != 0 || r.jit.blBytes != 0 {
		t.Errorf("the tier holds %d functions' code, %d bytes, of a program dropped", n, r.jit.blBytes)
	}
}
