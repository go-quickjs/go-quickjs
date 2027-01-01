//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"bufio"
	"fmt"
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jitWorkRecord is the compile work TestJITCompileWork records.
const jitWorkRecord = "testdata/jit_work.txt"

// jitWorkUpdate is the environment variable that has TestJITCompileWork
// write its record anew, where a change means to move it.
const jitWorkUpdate = "QUICKJS_JIT_WORK"

// A compile's work, by measure, for a fixed corpus -- a function of each
// of TestJITCompileLinear's shapes at a few hundred values, the long
// functions of TestJITLongCode and TestJITManySlots, the first compiled
// again after deoptimizations too, and the micro-benchmarks' asm.js
// kernels -- holds to the figures recorded
// (testdata/jit_work.txt), so that a change that makes the compiler do
// much more work fails here without anyone timing it: the spill classes
// had made the allocator's hints four to six times as long on Octane's
// asm.js suites, which only a run of -jitcompile showed; the int phis'
// sets of every block (ssa's intPhiUses) had made 2,000 diamonds'
// Optimize allocate 1.57 times what it does, and the hints' lists,
// searched from their start, a function of 400 statements' lowering ask
// 59 times the entries and its recording 239 times.
//
// The measures are work, not time, the same on every machine: the steps
// of the lowering's hints (ir.Program's HintSteps), of the VM's recording
// of them and of the element lists (jitEntry's hintSteps), and of the
// feedback's answers to the build (jitNativeData's steps); of the SSA,
// the bytes its build and Optimize allocate, how many values and blocks
// Optimize leaves, the builds thrown away before the one compiled and
// their values (Discarded), the holder sets' steps (HolderSteps), the
// string builders' (BuilderSteps) and escape analysis' walks
// (EscapeRounds); of the backend, for each CPU of
// jitCPUVariants, each compiled on any host from the same SSA, each
// phase's steps in the loops whose length is not the item's own
// (mir.Times' Steps) and the bytes it allocates; and the bytes each phase
// allocates in workspaces the same compile has grown (warm), for each
// architecture's CPU of every feature, which hold the workspaces'
// discipline -- a
// table a compile no longer cuts from them, or that they no longer keep,
// shows there, where a compile outside them allocates its tables
// whatever it does. The collector is off while they are counted. A count of
// steps, values or blocks is the record's within 10% either way -- they do
// not vary from one run to the next, so a change that moves one by more
// is a change of the compiler's work, to record if it is meant -- and one
// of bytes no more than 25% above it, a Go release's allocations
// differing from another's. The bytes are held only in the build the
// record is made in (jitWorkPlainBuild): one with the verifier's checks,
// the race detector or checkptr allocates as it goes, and its steps, but
// the feedback's, values and blocks are held still. Where a change means to move them,
// the record is written anew by QUICKJS_JIT_WORK=update, in that build,
// and the change's commit says why.
func TestJITCompileWork(t *testing.T) {
	if !jitSSABackend || testing.Short() {
		t.Skip("no SSA backend on this architecture, or short")
	}
	holdCollector(t)
	got := map[string]int64{}
	var order []string
	put := func(item, what string, n int64) {
		k := item + " " + what
		if _, ok := got[k]; !ok {
			order = append(order, k)
		}
		got[k] = n
	}
	corpus := jitWorkCorpus(t)
	for _, it := range corpus {
		jitWorkOf(t, it, put)
	}
	plain, why := jitWorkPlainBuild()
	// fewest measures the bytes of an item again and keeps the fewest. They
	// are the process's: a thread the Go runtime starts meanwhile adds its
	// own, 5,320 of Go 1.27's, to the phase it falls in. The compile
	// allocates the same each time, so the fewest are its own.
	fewest := func(it jitWorkItem) {
		jitWorkOf(t, it, func(item, what string, n int64) {
			if k := item + " " + what; strings.HasSuffix(k, " bytes") && n < got[k] {
				t.Logf("%s: %d, and %d measured again", k, got[k], n)
				got[k] = n
			}
		})
	}
	if os.Getenv(jitWorkUpdate) == "update" {
		if !plain {
			t.Fatalf("the record is written in the plain build, not one %s", why)
		}
		for range 2 {
			for _, it := range corpus {
				fewest(it)
			}
		}
		var b strings.Builder
		b.WriteString("# The compile work of TestJITCompileWork's corpus, written by\n")
		b.WriteString("# QUICKJS_JIT_WORK=update go test -tags quickjs_jit ./internal/vm -run '^TestJITCompileWork$'\n")
		for _, k := range order {
			fmt.Fprintf(&b, "%s %d\n", k, got[k])
		}
		if err := os.WriteFile(jitWorkRecord, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want := readJITWorkRecord(t)
	if !plain {
		t.Logf("bytes not held: a build %s", why)
	}
	// more reports whether g bytes are too many for the w recorded.
	more := func(g, w int64) bool { return float64(g) > 1.25*float64(w)+4096 }
	// An item with too many is measured again.
	for range 3 {
		for _, it := range corpus {
			for k, w := range want {
				if plain && strings.HasPrefix(k, it.name+" ") && strings.HasSuffix(k, " bytes") && more(got[k], w) {
					fewest(it)
					break
				}
			}
		}
	}
	for _, k := range order {
		w, ok := want[k]
		if !ok {
			countErrorf(t, "%s: %d, not in %s: write it with %s=update", k, got[k], jitWorkRecord, jitWorkUpdate)
			continue
		}
		if !plain && strings.HasSuffix(k, " ssa feedback steps") {
			// The verifier asks of each state's site whether it is built
			// generic (ssa's checkLearned).
			continue
		}
		g := got[k]
		if strings.HasSuffix(k, " bytes") {
			if plain && more(g, w) {
				countErrorf(t, "%s: %d, %.2f times the %d recorded: a change that means it records it anew (%s=update)", k, g, float64(g)/float64(max(w, 1)), w, jitWorkUpdate)
			}
			continue
		}
		if math.Abs(float64(g-w)) > 0.10*float64(w)+16 {
			countErrorf(t, "%s: %d, %.2f times the %d recorded: a change that means it records it anew (%s=update)", k, g, float64(g)/float64(max(w, 1)), w, jitWorkUpdate)
		}
	}
	for k := range want {
		if _, ok := got[k]; !ok {
			countErrorf(t, "%s: recorded, not measured: write the record anew (%s=update)", k, jitWorkUpdate)
		}
	}
}

// jitWorkPlainBuild reports whether the test is built as the record is
// made, with nothing that changes what the compiler allocates, or else
// with what: the verifier's tags or the race detector's (jitWorkPlainTags),
// or compiler flags -- checkptr's instrumentation -- or a sanitizer, as
// the binary's build settings name them.
func jitWorkPlainBuild() (bool, string) {
	if !jitWorkPlainTags {
		return false, "with the verifier's or the race detector's tags"
	}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return false, "whose settings are unknown"
	}
	for _, s := range bi.Settings {
		switch s.Key {
		case "-gcflags":
			if s.Value != "" {
				return false, "with -gcflags " + s.Value
			}
		case "-race", "-msan", "-asan":
			if s.Value == "true" {
				return false, "with " + s.Key
			}
		}
	}
	return true, ""
}

// readJITWorkRecord reads jitWorkRecord: a line of an item, a measure and
// its figure each, past comments.
func readJITWorkRecord(t *testing.T) map[string]int64 {
	t.Helper()
	f, err := os.Open(jitWorkRecord)
	if err != nil {
		t.Fatalf("%v: write it with %s=update", err, jitWorkUpdate)
	}
	defer f.Close()
	m := map[string]int64{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		i := strings.LastIndexByte(line, ' ')
		n, err := strconv.ParseInt(line[i+1:], 10, 64)
		if i < 0 || err != nil {
			t.Fatalf("%s: a malformed line %q", jitWorkRecord, line)
		}
		m[line[:i]] = n
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return m
}

// jitWorkItem is a function of the corpus, by name: build makes its SSA,
// from its lowered program and its feedback as a compile of it would, in
// the workspace it is given, or in none, with the steps its feedback's
// answers took (jitNativeData's steps); lower is the steps its lowering's
// hints took (ir.Program's HintSteps), and record those the VM's
// recording of its hints and element lists took (jitEntry's hintSteps).
type jitWorkItem struct {
	name          string
	build         func(*ssa.Workspace) (*ssa.Func, int)
	lower, record int
}

// jitWorkCorpus is TestJITCompileWork's functions: one of each of
// TestJITCompileLinear's shapes at 400 values, its objects at 200, run
// once in a runtime with the JIT (after a run of the interpreter's, where
// the shape's hints come from the lattice); a loop whose callee, inlined,
// is peeled with it
// (jitWorkPeelSource); and the micro-benchmarks' asm.js kernels, compiled
// at their module's link.
func jitWorkCorpus(t *testing.T) []jitWorkItem {
	t.Helper()
	plain := func(*Runtime) []Value { return []Value{Float(3), Float(2)} }
	shapes := []struct {
		name string
		src  func(string, int) string
		args func(r *Runtime) []Value
		feed bool
	}{
		{"blocks", linearBlocksSource, plain, false},
		{"guards", linearGuardsSource, plain, false},
		{"spill", func(name string, n int) string { return spillMoreHelpers + spillMoreSource(name, n, 150) }, func(r *Runtime) []Value {
			return []Value{Float(1.25), Float(0.5), Float(7), spillMoreObject(r, 0), Str(r.newString("pp")), Float(2)}
		}, false},
		{"loops", linearLoopsSource, plain, false},
		{"groups", linearGroupsSource, plain, false},
		{"peel", jitWorkPeelSource, plain, false},
		{"called", jitWorkCalledSource, plain, false},
		{"held", jitWorkHeldSource, plain, false},
		{"holders", jitWorkHoldersSource, jitWorkHoldersArgs, false},
		{"branches", jitWorkBranchesSource, plain, false},
		{"natives", jitWorkNativesSource, plain, false},
		{"diamonds", linearDiamondsSource, plain, false},
		{"hints", linearHintsSource, plain, true},
		{"elemlists", linearElemListsSource, linearElemListsArgs, false},
		{"deoptlists", linearElemListsSource, linearElemListsArgs, false},
		{"objects", linearObjectsSource, plain, false},
		{"builders", linearBuildersSource, linearElemListsArgs, true},
		{"subclasses", jitWorkSubclassesSource, plain, false},
		// TestJITLongCode's function, of more statements, some 2 MB of code,
		// and TestJITManySlots' of 1,000 locals.
		{"long", longCodeSource, func(r *Runtime) []Value {
			return []Value{Float(1), longCodeObject(r, Float(5), Float(1)), Float(2)}
		}, false},
		// The same after its code has deoptimized at the loop's top and at its
		// bottom, compiled again from what those taught it.
		{"again", longCodeSource, func(r *Runtime) []Value {
			return []Value{Float(1), longCodeObject(r, Float(5), Float(1)), Float(2)}
		}, false},
		{"slots", func(name string, n int) string { return manySlotsHelpers + manySlotsSource(name, n) }, func(r *Runtime) []Value {
			return []Value{Float(2), Float(1)}
		}, false},
	}
	// Each at 400 values but those whose cost is past the record's
	// margins only at a larger size: 2,000 diamonds, whose int phis' sets
	// of every block (intPhiUses) had been half again Optimize's bytes
	// there and a tenth at 400; and the objects alive at once at 200,
	// below the slots past which every object is made without escape
	// analysis' walk (abi.MaxRecords); and the subclasses' base constructor
	// at twelve, past the layouts a site of it is compiled for.
	sizes := map[string]int{"diamonds": 2000, "long": longCodeWorkStatements, "again": longCodeWorkStatements, "slots": 1000, "objects": 200, "subclasses": 12}
	var items []jitWorkItem
	for _, sh := range shapes {
		n := 400
		if m, ok := sizes[sh.name]; ok {
			n = m
		}
		name := fmt.Sprintf("%s%d", sh.name, n)
		r := linearRuntime(t, sh.src(name, n))
		r.jitMemoryLimit = 1 << 36
		spillMoreCollect(r)
		linearFirstCall(r, name, sh.args(r), sh.feed)
		if sh.name == "again" {
			jitWorkAgain(t, r, name)
		}
		fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
		cl := r.objFn(fn.Object()).closure
		key := r.jitRegKeyOf(cl)
		e := r.jit.regCache[key]
		if e == nil || e.p == nil {
			t.Fatalf("%s: not lowered", name)
		}
		build := jitWorkBuild(t, r, e.p, cl, cl.reg)
		if f, _ := build(nil); sh.name == "peel" && (f.Peel.Loops == 0 || len(f.Inlined) == 0) {
			t.Fatalf("%s: %d loops peeled, %d callees inlined: its callee's frame is not copied", name, f.Peel.Loops, len(f.Inlined))
		}
		if sh.name == "called" || sh.name == "held" {
			if f, _ := build(nil); f.Discarded == 0 {
				t.Fatalf("%s: no build thrown away", name)
			}
		}
		if sh.name == "natives" {
			f, _ := build(nil)
			calls := 0
			for _, b := range f.Blocks {
				for _, v := range b.Values {
					if v.Calls() != nil {
						calls++
					}
				}
			}
			if calls < n/8 {
				t.Fatalf("%s: %d native calls, want %d", name, calls, n/8)
			}
		}
		l := r.jit.regLearned[key]
		if sh.name == "subclasses" {
			base, _ := r.GetProp(Obj(r.Global()), r.Intern("Base"))
			met := 0
			for i := range r.objFn(base.Object()).closure.ic {
				if jitCacheMegamorphic(&r.objFn(base.Object()).closure.ic[i]) {
					met++
				}
			}
			if met != 10 {
				t.Fatalf("%s: %d of the base's ten writes met more layouts than a site is compiled for", name, met)
			}
		}
		if sh.name == "hints" && (l == nil || len(l.regHints.StringAdds) < 400 || len(l.regHints.StringReads) < 400 || len(l.regHints.ElementReads) < 400) {
			t.Fatalf("%s: not hinted from the lattice", name)
		}
		if sh.name == "elemlists" && (l == nil || len(l.stringReads) < n) {
			t.Fatalf("%s: its reads not learned as strings' at native code's calls of Go", name)
		}
		if sh.name == "deoptlists" && (l == nil || len(l.failed) < 2*n) {
			t.Fatalf("%s: its reads and additions not learned as sites that failed", name)
		}
		it := jitWorkItem{name: name, build: build, lower: e.p.HintSteps}
		if l != nil {
			it.record = l.hintSteps
		}
		items = append(items, it)
	}
	src, err := os.ReadFile("../v8bench/microbench_extra.js")
	if err != nil {
		t.Fatal(err)
	}
	r := jitRuntimeForTest(t, Config{JIT: true})
	// Each micro-benchmark called once, as TestAsmJITMicroKernels calls
	// them: its kernel linked, and its typed code compiled at the link.
	var calls []string
	for _, name := range []string{"adler", "crc32", "copy", "fnv", "fnv8", "dot", "fib", "call_leaf", "switch", "table"} {
		calls = append(calls, "asm_"+name+"(8192)")
	}
	prog := "var global_res;\n" + string(src) + "\nvar asmMicro = extra_asm_kernels();\n" + strings.Join(calls, ";\n")
	if _, err := r.Run(compileForTest(t, prog)); err != nil {
		t.Fatal(err)
	}
	m, _ := r.GetProp(Obj(r.Global()), r.Intern("asmMicro"))
	for _, name := range []string{"adler", "crc", "copy", "fnv", "fnv8", "dot", "fib", "callLeaf", "table"} {
		f, _ := r.GetProp(m, r.Intern(name))
		if !f.IsObject() || r.objFn(f.Object()) == nil {
			t.Fatalf("asm %s: no function", name)
		}
		cl := r.objFn(f.Object()).closure
		tc := cl.regTyped
		if tc == nil || tc.typedExt().twin == nil {
			t.Fatalf("asm %s: no typed code", name)
		}
		tw := tc.typedExt().twin
		key := r.jitRegKeyOf(tw)
		e := r.jit.regCache[key]
		if e == nil || e.p == nil {
			t.Fatalf("asm %s: not lowered", name)
		}
		it := jitWorkItem{name: "asm_" + name, build: jitWorkBuild(t, r, e.p, tw, tc), lower: e.p.HintSteps}
		if l := r.jit.regLearned[key]; l != nil {
			it.record = l.hintSteps
		}
		items = append(items, it)
	}
	return items
}

// jitWorkAgain has the native code of name, a function of longCodeSource's,
// deoptimize at its loop's top, where o.v is a string, and compiled again, at
// its bottom, where o.w is one; and compiled again.
func jitWorkAgain(t *testing.T, r *Runtime, name string) {
	t.Helper()
	fn, _ := r.GetProp(Obj(r.Global()), r.Intern(name))
	str := func() Value { return Str(r.newString("x")) }
	for _, o := range [][2]Value{{str(), Float(1)}, {Float(5), str()}} {
		before := r.RegNativeStats()
		res := r.RegNativeCall(fn, []Value{Float(1), longCodeObject(r, o[0], o[1]), Float(2)}, false)
		after := r.RegNativeStats()
		if res.Skipped != "" || after.Guards != before.Guards+1 {
			t.Fatalf("%s: %d deoptimizations, want 1 (%s)", name, after.Guards-before.Guards, res.Skipped)
		}
	}
	if res := r.RegNativeCall(fn, []Value{Float(1), longCodeObject(r, Float(5), Float(1)), Float(2)}, false); !res.Compiled {
		t.Fatalf("%s: not compiled again", name)
	}
}

// jitWorkBuild is a build of p, cl's register code c lowered, as the JIT
// builds it: its feedback asked anew at each; in w, or, w nil, in no
// workspace; with the steps its feedback's answers took (jitNativeData's
// steps).
func jitWorkBuild(t *testing.T, r *Runtime, p *ir.Program, cl *closure, c *regCode) func(*ssa.Workspace) (*ssa.Func, int) {
	return func(w *ssa.Workspace) (*ssa.Func, int) {
		var f *ssa.Func
		var err error
		fb := r.jitRegFeedbackFor(cl, p)
		if w != nil {
			f, err = ssa.BuildIn(w, p, fb)
		} else {
			f, err = ssa.BuildWith(p, fb)
		}
		if err != nil {
			t.Fatal(err)
		}
		jitRegShape(f, p, cl, c)
		steps := 0
		if fb != nil && fb.nat != nil {
			steps = fb.nat.steps
		}
		return f, steps
	}
}

// jitWorkBranchesSource is n small branches in a loop, each a compare
// and a jump over a block of a few instructions, and an else's jump past
// it, with the loop's guards' jumps to their stubs past them all: most of
// the jumps shortened, and the encoding's every label moved back by what
// those before it remove, which a search of the jumps shortened, made for
// each jump and each label, had made 3.4 times the encoding's work on
// Octane's Mandreel and Typescript.
func jitWorkBranchesSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %s(a, rounds) {\nvar t = 0;\nfor (var r = 0; r < rounds; r++) {\n", name)
	for i := range n / 4 {
		fmt.Fprintf(&b, "if (a + r > %d) t = t + %d; else t = t - r;\n", i%7, i)
	}
	b.WriteString("}\nreturn t;\n}\n")
	return b.String()
}

// jitWorkSubclassesSource is n subclasses of one constructor of ten fields,
// each calling it on its new object through Function.prototype.call, as
// classes compiled to functions do, and one object of each made in a loop.
// All have run before, so that the base's writes have met more layouts
// than a site is compiled for: what a compile does with a write to an
// object it made itself, where the site's feedback names no layout. No
// other item has a constructor that writes to its object.
func jitWorkSubclassesSource(name string, n int) string {
	var b strings.Builder
	b.WriteString("function Base(x) {\n")
	for i := range 10 {
		fmt.Fprintf(&b, "this.f%d = x + %d;\n", i, i)
	}
	b.WriteString("}\n")
	for i := range n {
		fmt.Fprintf(&b, "function Sub%d(x) { Base.call(this, x); this.own%d = x; }\n", i, i)
		fmt.Fprintf(&b, "Sub%d.prototype = Object.create(Base.prototype);\n", i)
	}
	fmt.Fprintf(&b, "function %s(a, rounds) {\nvar t = 0;\nfor (var r = 0; r < rounds; r++) {\n", name)
	for i := range n {
		fmt.Fprintf(&b, "HELD[%d] = new Sub%d(a);\n", i, i)
	}
	fmt.Fprintf(&b, "t = t + HELD[r].f3;\n}\nreturn t;\n}\nvar HELD = [];\nfor (var i = 0; i < 4; i++) %s(1, 2);\n", name)
	return b.String()
}

// jitWorkHoldersSource is n values read from cells whose objects only
// cells hold (ssa's Holder): a property of a property, its holder's cell
// then stored over, and an element of a split's array, a call's result,
// across the next split -- the holder sets' work, which a walk for each
// value at each store had made superlinear.
func jitWorkHoldersSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %s(o, p, t, rounds) {\nvar s = 0;\nfor (var r = 0; r < rounds; r++) {\n", name)
	for i := range n / 12 {
		fmt.Fprintf(&b, "var a%d = o.p.q;\no.p = p;\nvar b%d = t.split(',')[0];\nvar c%d = t.split(',')[1];\n", i, i, i)
		fmt.Fprintf(&b, "s = s + a%d.length + b%d.length + c%d.length;\no.p = o.r;\n", i, i, i)
	}
	b.WriteString("}\nreturn s;\n}\n")
	return b.String()
}

// jitWorkHoldersArgs are jitWorkHoldersSource's arguments: {p: {q}, r:
// {q}}, {q} and a string to split.
func jitWorkHoldersArgs(r *Runtime) []Value {
	inner := func(q string) Value {
		o := Obj(r.NewObject())
		if err := r.SetProp(o, r.Intern("q"), Str(r.newString(q))); err != nil {
			panic(err)
		}
		return o
	}
	o := Obj(r.NewObject())
	for _, kv := range []struct {
		k string
		v Value
	}{{"p", inner("ab")}, {"r", inner("cd")}} {
		if err := r.SetProp(o, r.Intern(kv.k), kv.v); err != nil {
			panic(err)
		}
	}
	return []Value{o, inner("ef"), Str(r.newString("gh,ij")), Float(2)}
}

// jitWorkPeelSource is a function named name whose loop calls n callees,
// each reading three properties of its argument, two shapes of which it
// has met: each callee is inlined, and its frame copied for the loop's
// peeled turn (peel.go's cloneOne), whose build asks of the same
// property sites what the callee's asks.
func jitWorkPeelSource(name string, n int) string {
	var b strings.Builder
	for i := range n / 100 {
		fmt.Fprintf(&b, "function %s_get%d(o) { return o.x * o.y + o.z + %d }\n", name, i, i)
	}
	fmt.Fprintf(&b, "function %s(a, rounds) {\nconst os = [{x: 1, y: 2, z: 3}, {z: 4, y: 3, x: 2}]\nlet s = 0\n", name)
	b.WriteString("for (let i = 0; i < rounds * 100; i++) {\nconst o = os[i & 1]\n")
	for i := range n / 100 {
		fmt.Fprintf(&b, "s += %s_get%d(o)\n", name, i)
	}
	b.WriteString("}\nreturn s + a\n}\n")
	fmt.Fprintf(&b, "%s(1, 2)\n", name)
	return b.String()
}

// jitWorkCalledSource is a function that makes n/20 closures it only calls,
// each past a few additions: its first build finds them, and is thrown
// away for the one that inlines them.
func jitWorkCalledSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %s(a, rounds) {\nvar s = 0;\nfor (var r = 0; r < rounds; r++) {\n", name)
	for i := range n / 20 {
		fmt.Fprintf(&b, "var f%d = function (x) { return x + a + %d; };\n%ss = f%d(s);\n", i, i, strings.Repeat("s = s * 2 - a;\n", 6), i)
	}
	b.WriteString("}\nreturn s;\n}\n")
	return b.String()
}

// jitWorkHeldSource is a function that makes a closure it hands on, and
// ends in a call in tail position it inlines: its first build finds nothing
// to inline of the closure, holds back what it does at that call (ssa's
// builder.heldBack), and is thrown away for one that does it.
func jitWorkHeldSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "var %s_kept;\nfunction %s_last(x) { return x + 1; }\n", name, name)
	fmt.Fprintf(&b, "function %s(a, rounds) {\n\"use strict\";\nvar s = 0;\n%s_kept = function (x) { return x + a; };\n", name, name)
	for range n / 3 {
		b.WriteString("s = s * 2 - a;\n")
	}
	fmt.Fprintf(&b, "return %s_last(s);\n}\n", name)
	return b.String()
}

// jitWorkNativesSource is n/4 calls of a script function, most of them not
// inlined but native calls, with a dozen numbers and objects alive over each:
// the records of the calls' states, decided a call at a time, each in the
// compile's own lists.
func jitWorkNativesSource(name string, n int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "function %s_sum() { var t = 0; for (var k = 0; k < arguments.length; k++) t += arguments[k]; return t }\n", name)
	fmt.Fprintf(&b, "function %s(a, rounds) {\nvar s = 0;\n", name)
	for i := range 6 {
		fmt.Fprintf(&b, "var x%d = a + %d, o%d = {k: a};\n", i, i, i)
	}
	b.WriteString("for (var r = 0; r < rounds; r++) {\n")
	for i := range n / 4 {
		fmt.Fprintf(&b, "s = %s_sum(s, r, %d);\n", name, i)
	}
	b.WriteString("}\nreturn s")
	for i := range 6 {
		fmt.Fprintf(&b, " + x%d + o%d.k", i, i)
	}
	b.WriteString(";\n}\n")
	return b.String()
}

// jitWorkOf measures it's compile work (TestJITCompileWork), each figure
// given to put by measure: the steps of its lowering's hints, of the VM's
// recording of them, and of its feedback's answers to the build; the
// SSA's build and Optimize; the backend's, for each CPU of
// jitCPUVariants, in no workspace, what the compile's tables cost; and in
// a workspace the same compile has grown, what the compile allocates once
// its tables are kept (warm) -- its code and what describes it, its
// feedback's answers, and what the workspaces do not yet hold -- for the
// CPU of each architecture that has every feature, which keeps the
// workspaces as any other does.
func jitWorkOf(t *testing.T, it jitWorkItem, put func(item, what string, n int64)) {
	t.Helper()
	var ms runtime.MemStats
	alloc := func() int64 {
		// Go's alone: a compile makes nothing of the engine's.
		runtime.ReadMemStats(&ms)
		return int64(ms.TotalAlloc)
	}
	opts := mir.Settings()
	opts.CheckAllocations, opts.CheckBudgets, opts.PoisonSpills = false, false, false
	put(it.name, "lowering hint steps", int64(it.lower))
	put(it.name, "recording hint steps", int64(it.record))
	for i, v := range jitCPUVariants {
		a0 := alloc()
		f, fbSteps := it.build(nil)
		a1 := alloc()
		ssa.Optimize(f)
		a2 := alloc()
		if i == 0 {
			put(it.name, "ssa build bytes", a1-a0)
			put(it.name, "ssa optimize bytes", a2-a1)
			put(it.name, "ssa values", int64(f.NumValues()))
			put(it.name, "ssa blocks", int64(len(f.Blocks)))
			// The builds thrown away before this one, and their values,
			// which "ssa values" leaves out.
			put(it.name, "ssa discarded builds", int64(f.Discarded))
			put(it.name, "ssa discarded values", int64(f.DiscardedValues))
			// The holder sets' dataflow (ssa's newHolderSets), each
			// cell and phi of cells a round, which its per-query walk
			// had been superlinear in: zlib's compiles 50 times as long.
			put(it.name, "ssa holder steps", int64(f.HolderSteps))
			put(it.name, "ssa feedback steps", int64(fbSteps))
			// The string builders' walks, which had been one over the
			// function and its states for each string.
			put(it.name, "ssa builder steps", int64(f.BuilderSteps))
			// Escape analysis' walks, which had been one for each
			// object past what an exit's records have room for.
			put(it.name, "ssa escape rounds", int64(f.EscapeRounds))
		}
		tm := &mir.Times{Clock: alloc}
		o := opts
		o.Timing = tm
		tm.Start()
		if _, err := v.compile(f, jitEncoding, o); err != nil {
			t.Fatalf("%s %s: %v", it.name, v.name, err)
		}
		for p := mir.PhasePrepare; p < mir.NumPhases; p++ {
			put(it.name, fmt.Sprintf("%s %s steps", v.name, p), tm.Steps[p])
			put(it.name, fmt.Sprintf("%s %s bytes", v.name, p), tm.Ticks[p])
		}
	}
	// Warm: each compiled twice in the same workspaces, rewound between as
	// a pooled workspace is (jit.PutWorkspace), the second measured.
	var sw ssa.Workspace
	for _, v := range jitCPUVariants {
		if v.name != "amd64-avx-padjcc" && v.name != "arm64-jscvt" {
			continue
		}
		var mw mir.Workspace
		for round := range 2 {
			a0 := alloc()
			f, _ := it.build(&sw)
			a1 := alloc()
			ssa.Optimize(f)
			a2 := alloc()
			tm := &mir.Times{Clock: alloc}
			o := opts
			o.Timing = tm
			tm.Start()
			if _, err := v.compileIn(&mw, f, jitEncoding, o); err != nil {
				t.Fatalf("%s %s, in a workspace: %v", it.name, v.name, err)
			}
			sw.RewindAt(0)
			mw.RewindAt(0)
			if round == 0 {
				continue
			}
			if v.arch == "amd64" {
				put(it.name, "warm ssa build bytes", a1-a0)
				put(it.name, "warm ssa optimize bytes", a2-a1)
			}
			for p := mir.PhasePrepare; p < mir.NumPhases; p++ {
				put(it.name, fmt.Sprintf("warm %s %s bytes", v.name, p), tm.Ticks[p])
			}
		}
	}
}
