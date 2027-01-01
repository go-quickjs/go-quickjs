//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package main

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"maps"
	"math"
	"os"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"time"
	"unsafe"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/v8bench"
	"github.com/go-quickjs/go-quickjs/internal/vm"

	// Imported after vm, in a group of its own: the linker lays out the
	// packages linked before vm in the order they are first imported, and
	// a benchmark tool's imports must not decide where the engine's
	// packages -- jsnum, fdlibm, wtf8, go-intl's -- lie.
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// V8BENCH_JITPAD is where the JIT places its first code in its arena
// (jit.FirstOffset), V8BENCH_JITSEED how it varies where it places the
// rest (jit.LayoutSeed), and V8BENCH_JITLINE how far into its cache line
// each function's code starts (jit.LineOffset). V8BENCH_JITDEPTH, where
// set, is how deep the JIT's builds inline, below the bound they inline
// to (ssa.InlineDepthLimit): one build measures what inlining deeper
// costs.
func init() {
	jit.FirstOffset, _ = strconv.Atoi(os.Getenv("V8BENCH_JITPAD"))
	jit.LayoutSeed, _ = strconv.ParseUint(os.Getenv("V8BENCH_JITSEED"), 10, 64)
	jit.LineOffset, _ = strconv.Atoi(os.Getenv("V8BENCH_JITLINE"))
	ssa.InlineDepthLimit, _ = strconv.Atoi(os.Getenv("V8BENCH_JITDEPTH"))
}

// reportAll is V8BENCH_JITREPORTALL: where set, -jitreport lists every
// function the JIT compiled that ran, with the calls of Go each made, and
// every kind of host exit, call of Go and finish in the interpreter, not
// the busiest alone -- what internal/cmd/v8bench/jitdiff compares.
var reportAll = os.Getenv("V8BENCH_JITREPORTALL") != ""

// jitHeldLimit is the memory limit -jitheld runs at where GOMEMLIMIT sets
// none: the collector off, a heap grows without bound, and at the limit
// it collects. Two runs of one build at 3 GiB make the same compiles,
// Octane's and Are We Fast Yet's, which pass it.
const jitHeldLimit = 3 << 30

// jitReport is the report's state: what the JIT had done when the last
// benchmark ended, the counters and each function's, in the runtime it ran
// in (rt). A benchmark run in another runtime -- ssr's Render and fresh's
// benchmarks each make their own -- is counted from nothing: counted from
// what the last one's runtime had done, its counters had come out negative,
// ssr's Render's host exits at get_prop -24 after FirstRender.
var jitReport jitReportState

type jitReportState struct {
	// crashes is how many of the runtime's compiles had crashed at the
	// last report (vm.Runtime's JITCrashes), and crashCounts each crash's
	// count then.
	crashes     int
	crashCounts map[string]int
	// baseline is the baseline tier's at the last report.
	baseline vm.JITBaselineStats
	exits    map[string]int64
	rt       weak.Pointer[vm.Runtime]
	stats    vm.JITStats
	shapes   vm.ShapeStats
	// inside is JITInsideCounts at the last report.
	inside  [4]uint64
	flushed uint64
	// topDeopts is JITTopDeopts at the last report.
	topDeopts          uint64
	funcs              map[string]vm.JITFunction
	hostOps            map[string]uint64
	goCallOps          map[string]uint64
	nested, levels     uint64
	levelsMade, putOff uint64
	// prunes and pruneSteps are RegNativeStats' LearnedPrunes and
	// LearnedPruneSteps as the last benchmark left them.
	prunes, pruneSteps uint64
	// learnedCalls is RegNativeStats' LearnedGoCalls.
	learnedCalls uint64
	// putOffBuiltins and madeBuiltins are RegNativeStats'
	// BuiltinFramesPutOff and BuiltinFramesMade as the last benchmark left
	// them.
	putOffBuiltins, madeBuiltins uint64
	ended                        map[string]uint64
	// inlineRefused and inlineRefusedIn are RegNativeStats' InlineRefused
	// and InlineRefusedIn as the last benchmark left them.
	inlineRefused, inlineRefusedIn map[string]uint64
	// bridge is the runtime's bridge counts at the last report
	// (JITBridgeCounts).
	bridge [3]uint64
	// newToGo is the runtime's JITBridgeNewToGo at the last report.
	newToGo uint64
	// in is the runtime's counts of the optimizing tier's calls by the
	// handlers at the last report (JITInCounts).
	in [4]uint64
	// link is the runtime's JITLinkCounts at the last report.
	link [3]uint64
	// cmp is the runtime's counts of the comparisons and operators the
	// native routine made, and those it left to Go with no frame, at the
	// last report (JITCompareCounts).
	cmp [3]uint64
	// inlineDue is the runtime's JITInlineDueNow at the last report.
	inlineDue uint64
	// tailGiven is the runtime's JITTailGiven at the last report.
	tailGiven uint64
	// rebinds is the runtime's JITInRebinds at the last report.
	rebinds uint64
	// inRefused is the runtime's JITInRefusals at the last report.
	inRefused map[string]uint64
	// goEntries, takes and judged are the runtime's JITGoEntries,
	// JITBridgeTakes and JITSlowJudged at the last report.
	goEntries map[string]uint64
	takes     [2]uint64
	judged    [2]uint64
	// unnamed and noEntry are the runtime's JITUnnamedLevels and
	// JITNoEntryRefusals at the last report.
	unnamed, noEntry uint64
	// loopRuns and loopRunsBy are the runtime's JITLoopRuns and
	// JITLoopRunsBy at the last report.
	loopRuns   uint64
	loopRunsBy map[string]uint64
	// unlooped is the runtime's JITLoopUnneeded at the last report.
	unlooped uint64
	// unwound is the runtime's JITUnwoundLevels at the last report.
	unwound [2]uint64
}

// codeDump is -jitcode's file, open until the process exits.
var codeDump *os.File

// reportStart has the runtime's JIT note what it skips, for the report,
// and write its code, for -jitcode. The report is asked for last: it makes
// the runtime's JIT, which takes the backend's switches as they are then
// (mir.Settings) -- made before the code dump set mir.Annotate, its code
// had had no marks and no listings.
func reportStart(r runtimeOf) {
	if *jitPadFlag {
		// Before the runtime's JIT state is made, which takes its
		// encoding then.
		vm.JITPadJCC()
	}
	if *jitCodeFlag != "" && vm.JITCodeHook == nil {
		codeDump = startCodeDump(*jitCodeFlag)
	}
	if *jitTierFlag != "" && vm.JITTierHook == nil {
		startTierTrace(*jitTierFlag)
	}
	if *jitReportFlag && vm.JITCompileClock == nil {
		// The runtime goroutine's part of the compiles, which the report
		// prints (reportGoroutineTimes), timed without the tier trace too.
		vm.JITCompileClock = v8bench.Clock
	}
	if *jitHeldFlag && vm.JITCompileRepeat == 0 {
		debug.SetGCPercent(-1)
		if debug.SetMemoryLimit(-1) == math.MaxInt64 {
			// GOMEMLIMIT sets none: the collector off held Octane's Game
			// Boy at a 6.75 GB heap, 159 MB of it live, where a limit
			// collects only near it.
			debug.SetMemoryLimit(jitHeldLimit)
		}
		vm.JITHoldClocks()
		// Before the runtime's JIT state is made, as JITPadJCC above.
		vm.JITHoldEdgeClock()
		if !*jitOnceFlag {
			// The arm64 compiles are its repeats.
			vm.JITCompileRepeat = 1
		}
	}
	if *jitTimeFlag > 0 && mir.Timing == nil {
		mir.Timing = &mir.Times{Clock: func() int64 { return int64(v8bench.Clock()) }}
		vm.JITCompileRepeat = *jitTimeFlag - 1
	}
	if *jitReportFlag {
		hostaccess.VM(r.rt).SetJITReport(true)
	}
	if n, ic := *warmUpFlag, *afterICFlag; n > 0 || ic > 0 {
		if n == 0 {
			n = 400
		}
		if ic == 0 {
			ic = n * 500 / 400
		}
		hostaccess.VM(r.rt).SetJITWarmUp(n, ic)
	}
	baselineSwitches()
	vm.JITBaselineCount = *blCountFlag
	if *blCodeFlag != "" && vm.JITBaselineHook == nil {
		f, err := os.Create(*blCodeFlag)
		if err != nil {
			fmt.Fprintln(os.Stderr, "v8bench:", err)
			os.Exit(1)
		}
		w := bufio.NewWriter(f)
		vm.JITBaselineHook = func(base uintptr, size, cold int, ops []bytecode.ROp, offs []uint32, coldAt []uint32, coldTags []string) {
			names := make([]string, len(ops))
			for i, op := range ops {
				names[i] = op.String()
			}
			b, _ := json.Marshal(struct {
				Base       uint64
				Size, Cold int
				Ops        []string
				Offs       []uint32
				ColdAt     []uint32
				ColdTags   []string
			}{uint64(base), size, cold, names, offs, coldAt, coldTags})
			w.Write(append(b, '\n'))
			w.Flush()
		}
	}
}

// reportTimes prints, for -jitcompile, how long the compiles since the last
// benchmark took, phase by phase, in milliseconds per run of them all.
func reportTimes() {
	t := mir.Timing
	if t == nil {
		return
	}
	runs := float64(*jitTimeFlag)
	var total int64
	fmt.Printf("  jit compile, ms per run (%d runs, %d compiles each):", *jitTimeFlag, t.Compiles / *jitTimeFlag)
	for p := range mir.NumPhases {
		fmt.Printf(" %s %.2f", p, float64(t.Ticks[p])/runs/1e6)
		total += t.Ticks[p]
	}
	fmt.Printf(" total %.2f\n", float64(total)/runs/1e6)
	// The steps are the work the times are for (mir.Times' Steps), apart
	// from the machine: a phase whose time moves with its steps does more,
	// one whose time moves alone does the same more slowly.
	fmt.Printf("  jit compile, steps per run:")
	for p := range mir.NumPhases {
		if s := t.Steps[p]; s != 0 {
			fmt.Printf(" %s %.0f", p, float64(s)/runs)
		}
	}
	// The builds thrown away before the ones compiled, which the build's
	// steps leave out and its time does not.
	fmt.Printf("; %.0f builds thrown away, of %.0f values\n", float64(t.Discarded)/runs, float64(t.DiscardedValues)/runs)
	if n := runs - 1; n > 0 {
		fmt.Printf("  jit compile, heap per run: %.2f MB, %.0f objects\n", float64(t.Bytes)/n/(1<<20), float64(t.Objects)/n)
	}
	*t = mir.Times{Clock: t.Clock}
}

// jitCode is a line of -jitcode's file: a function's native code as it was
// placed -- where it runs (Addr), its bytes, how many of them are
// instructions (Text) -- and what the backend made each stretch of it for
// (mir.Mark), with the SSA it compiled. Seq orders the compiles: code
// flushed leaves its addresses to code placed after it.
type jitCode struct {
	Seq          int
	Name, Script string
	Line         int
	Addr         uint64
	Text         int
	Bytes        []byte
	Marks        []mir.Mark
	Listing      string
	// Spills counts the values the allocation spilled (mir.Code's
	// Spilled).
	Spills int
	// Arch is arm64 for native arm64 code and what -jitheld's repeated
	// compile made for arm64 (vm.JITCrossHook), and otherwise empty. States
	// hashes what the code's calls and exits are described by, and its
	// entries, with addresses left out (codeStates).
	Arch   string `json:",omitempty"`
	States string
	// Data are the offsets of the words among the instructions that are
	// data, not code: the call markers (mir.Code's Data).
	Data []int `json:",omitempty"`
	// Self is the VM's id of the code, which it stores as an immediate
	// where it names itself to Go (mir.Code's Self).
	Self uint64 `json:",omitempty"`
}

// exitView is what an exit description says, however it is kept: its
// slots and its inlined callees' frames listed in it, as they are
// written, not where the frame the descriptions share keeps them
// (abi.ExitDescriptor's Slots and Inlines).
type exitView struct {
	Kind, PC, Depth     uint32
	Site                int32
	Frame               *exitFrameView
	Slots               []exitSlotView
	LocalsReg, StackReg uint8
	Inline              []abi.ExitInline
}

// exitFrameView is the layout of the frame an exitView's slots are of.
// The slots are listed in each view, as the exit writes them, however the
// frame keeps them.
type exitFrameView struct {
	FrameLocals, ThisSlot, Locals int32
	Enc                           *abi.Encoding
}

// exitViews are c's exit descriptions as exitViews.
func exitViews(exits []*abi.ExitDescriptor) []exitView {
	views := make([]exitView, len(exits))
	frames := map[*abi.ExitFrame]*exitFrameView{}
	for i, d := range exits {
		fv := frames[d.Frame]
		f := d.Frame
		if fv == nil && f != nil {
			fv = &exitFrameView{f.FrameLocals, f.ThisSlot, f.Locals, f.Enc}
			frames[d.Frame] = fv
		}
		var slots []exitSlotView
		d.Slots(func(e *abi.ExitSlot) { slots = append(slots, exitSlotOf(f, e)) })
		views[i] = exitView{d.Kind, d.PC, d.Depth, d.Site, fv, slots, d.LocalsReg, d.StackReg, d.Inlines()}
	}
	return views
}

// callView is what a native call's state says, as exitView an exit's:
// the frame's layout, and the records' constant words where they are.
type callView struct {
	PC, Depth uint32
	Site      int32
	Frame     *exitFrameView
	Records   []callRecordView
}

// callRecordView is a call's record, its constant word in it.
type callRecordView struct {
	abi.CallRecord
	NumWord uint64
}

// callViews are calls as callViews.
func callViews(calls []*abi.CallState) []callView {
	views := make([]callView, len(calls))
	for i, st := range calls {
		v := callView{PC: st.PC, Depth: st.Depth, Site: st.Site}
		if f := st.Frame; f != nil {
			v.Frame = &exitFrameView{f.FrameLocals, f.ThisSlot, f.Locals, f.Enc}
		}
		view := func(r *abi.CallRecord) {
			rv := callRecordView{CallRecord: *r}
			if r.Num.Kind == abi.ExitConst && r.Num.N >= 0 && st.Frame != nil {
				rv.NumWord, rv.Num.N = st.Frame.Words[r.Num.N], 0
			}
			v.Records = append(v.Records, rv)
		}
		for i := range st.Records {
			view(&st.Records[i])
		}
		if st.Shared != 0 {
			st.Frame.EachCall(st.Shared, view)
		}
		views[i] = v
	}
	return views
}

// exitSlotView is a slot an exit writes, its constant word in it.
type exitSlotView struct {
	abi.ExitSlot
	ValueWord uint64
}

// exitSlotOf is e as an exitSlotView: a constant's word where it is, not
// its index among the frame's words.
func exitSlotOf(f *abi.ExitFrame, e *abi.ExitSlot) exitSlotView {
	v := exitSlotView{ExitSlot: *e}
	word := func(l *abi.ExitLoc) uint64 {
		if l.Kind != abi.ExitConst || l.N < 0 {
			return 0
		}
		w := f.Words[l.N]
		l.N = 0
		return w
	}
	v.ValueWord = word(&v.Value)
	return v
}

// goCallView is what a call of Go's state says of the call: not the
// VM's own (LeafForm, which the VM makes at the call's first, and which
// JSON has no form for: every code with a call of Go had hashed to the
// error's text), nor the encoding's constants, which every call shares.
type goCallView struct {
	Op, Keep  uint64
	PC, Depth uint32
	SetsPC    bool
	Fail      int32
	Args      []abi.GoCallArg
	BigScore  int32
	BigOff    bool
	LeafSeen  bool
	Inline    uintptr
	InlinePC  uint32
	Leaf      uintptr
	Unused    bool
}

// goCallViews are c's calls of Go as goCallViews.
func goCallViews(calls []*abi.GoCallState) []goCallView {
	views := make([]goCallView, len(calls))
	for i, st := range calls {
		views[i] = goCallView{st.Op, st.Keep, st.PC, st.Depth, st.SetsPC, st.Fail, st.Args, st.BigScore, st.BigOff, st.LeafSeen, st.Inline, st.InlinePC, st.Leaf, st.Unused}
	}
	return views
}

// codeStates is a hash of what c's code is described by. Numbers that may
// be addresses are left out, and an empty list is a nil one. An address is
// from 1<<22 up: an encoding's cells and routines (abi.Encoding's
// UndefinedCell, WriteBarrier, FuncData, ...) are the binary's statics,
// which linux/amd64 loads from 0x400000, below 1<<32, where every build
// puts them apart -- left in, they had every compile that exits differ
// between two builds there; a description's own numbers, its PCs, depths,
// offsets and counts, are far smaller, and its words of values (NaN-boxed,
// a double's bits) are past 1<<47. Of a value on the engine's heap the kind
// alone is said: the rest is where it lies there.
func codeStates(c *mir.Code) string {
	b, err := json.Marshal(struct {
		Entries                     map[int]int
		CallEntry, Resume, GenEntry int
		Calls                       []callView
		GoCalls                     []goCallView
		Exits                       []exitView
	}{c.Entries, c.CallEntry, c.Resume, c.GenEntry, callViews(c.Calls), goCallViews(c.GoCalls), exitViews(c.Exits)})
	if err != nil {
		return err.Error()
	}
	s := addressLike.ReplaceAllFunc(b, func(n []byte) []byte {
		if v, err := strconv.ParseUint(string(n), 10, 64); err == nil && v >= 1<<22 && v < 1<<47 {
			return []byte("0")
		} else if err == nil && v>>48 == heap.HeapRefPrefix {
			return strconv.AppendUint(nil, v>>32, 10)
		}
		return n
	})
	h := fnv.New64a()
	h.Write(bytes.ReplaceAll(s, []byte("null"), []byte("[]")))
	return strconv.FormatUint(h.Sum64(), 16)
}

var addressLike = regexp.MustCompile(`[0-9]{7,20}`)

// startCodeDump has the JIT write every function's code to path as it is
// compiled, a JSON line each, until the process exits.
func startCodeDump(path string) *os.File {
	f, err := os.Create(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "v8bench:", err)
		os.Exit(1)
	}
	w := bufio.NewWriter(f)
	enc := json.NewEncoder(w)
	mir.Annotate = true
	seq := 0
	vm.JITCodeHook = func(fn vm.JITFunction, text []byte, c *mir.Code) {
		seq++
		// Without the arena's alignment past the code, which nothing
		// writes: it is as the memory was, new or let go of by other code.
		text = text[:min(len(text), len(c.Bytes))]
		rec := jitCode{Seq: seq, Name: fn.Name, Script: fn.Script, Line: fn.Line, Text: c.Text, Bytes: text, Marks: c.Marks, Listing: c.Listing, Spills: c.Spilled(), Data: c.Data(), Self: c.Self()}
		if runtime.GOARCH == "arm64" {
			rec.Arch = "arm64"
			// arm64 has no constant pool after Text. Arena alignment is
			// not code, and may differ with the addresses in the code.
			rec.Bytes = text[:c.Text]
		}
		if *jitHeldFlag {
			rec.States = codeStates(c)
		}
		if len(text) > 0 {
			rec.Addr = uint64(uintptr(unsafe.Pointer(&text[0])))
		}
		if err := enc.Encode(rec); err != nil {
			fmt.Fprintln(os.Stderr, "v8bench: -jitcode:", err)
			os.Exit(1)
		}
		// Flushed at each, so that what a run that ends by os.Exit wrote
		// is all there.
		w.Flush()
	}
	if *jitHeldFlag {
		vm.JITCrossHook = func(fn vm.JITFunction, c *mir.Code, err error) {
			seq++
			rec := jitCode{Seq: seq, Name: fn.Name, Script: fn.Script, Line: fn.Line, Arch: "arm64"}
			if err != nil {
				rec.Listing = err.Error()
			} else {
				rec.Text, rec.Bytes, rec.States, rec.Data, rec.Self = c.Text, c.Bytes, codeStates(c), c.Data(), c.Self()
			}
			if err := enc.Encode(rec); err != nil {
				fmt.Fprintln(os.Stderr, "v8bench: -jitcode:", err)
				os.Exit(1)
			}
			w.Flush()
		}
	}
	return f
}

// Report prints what the JIT did while the benchmark ran: its counters,
// then the functions it compiled that were used, the busiest first, and
// those it refused or did not try, with why -- what a benchmark's coverage
// is made of. A function is named by its script and line.
func (r runtimeOf) Report(name string) {
	reportTimes()
	// All of it is one entry: a runtime left alone may be collected between two of its
	// lines, and while one is read.
	g := hostaccess.VM(r.rt).EnterEntry(true, nil)
	defer g.Exit()
	r.report(name)
	g.Complete()
}

// report is Report of a runtime that its caller has.
func (r runtimeOf) report(name string) {
	reportTier(r)
	// The register tier's crossings, where QJS_REGREPORT asks for them.
	vm.RegReport()
	if !*jitReportFlag {
		return
	}
	if vm.JITTierHook == nil {
		// Without -jittier, which prints them with its counts.
		reportGoroutineTimes(r)
	}
	v := hostaccess.VM(r.rt)
	st := v.JITStats()
	if was := jitReport.stats; jitReport.rt.Value() != v || st.Compiled < was.Compiled || st.Entries < was.Entries {
		// Another runtime, or one whose JIT was let go of and made
		// again: counted from nothing.
		jitReport = jitReportState{rt: weak.Make(v)}
	}
	reportCrashes(v)
	was := jitReport.stats
	fmt.Printf("  jit: %d compiled, %d compiled again, %d entries, %d guard failures, %d exits to Go, %d finished in the interpreter",
		st.Compiled-was.Compiled, st.Reoptimized-was.Reoptimized, st.Entries-was.Entries, st.Guards-was.Guards, st.Hosts-was.Hosts, st.Interpreted-was.Interpreted)
	if st.Baseline != 0 {
		// Those whose template had baseline code, which they went on in.
		fmt.Printf(", %d of them in baseline code", st.InBaseline-was.InBaseline)
	}
	if n := st.WentOn - was.WentOn; n != 0 {
		// Of those left at a loop's turn, the ones that went on natively
		// at its next back edge.
		fmt.Printf(", %d went on natively at their loop", n)
	}
	fmt.Println()
	fmt.Printf("  jit: %d callees inlined, %d instructions of them\n", st.Inlined-was.Inlined, st.InlinedCode-was.InlinedCode)
	// Any is a guard that fails whatever its site learned, its code
	// compiled again for nothing at each: jitdiff flags the first.
	top := v.JITTopDeopts()
	fmt.Printf("  jit: %d deoptimizations at sites past their bound\n", top-jitReport.topDeopts)
	jitReport.topDeopts = top
	flushed := v.JITCacheCounts()
	fmt.Printf("  jit: %d dropped to make room, %d compiles refused it; %d flushed unused; holds %.1f of %.1f MiB\n",
		st.Evicted-was.Evicted, st.Refused-was.Refused, flushed-jitReport.flushed,
		float64(st.Held)/(1<<20), float64(st.Budget)/(1<<20))
	fmt.Printf("  jit: %d codes let go of but in use, %d KiB, %d KiB at most\n", st.Retired, st.RetiredHeld>>10, st.RetiredMost>>10)
	fmt.Printf("  jit: %d contexts, %d at most, given back %d times\n", st.Contexts, st.ContextsMost, st.ContextsShrunk-was.ContextsShrunk)
	ins, noCtx, goNoCtx := v.JITBridgeCounts()
	fmt.Printf("  jit: %d calls entered code by the bridge, %d left to Go for no context free, %d runs Go did not enter for none\n",
		ins-jitReport.bridge[0], noCtx-jitReport.bridge[1], goNoCtx-jitReport.bridge[2])
	newToGo := v.JITBridgeNewToGo()
	fmt.Printf("  jit: %d constructions left to Go by the bridge's check after their object was made\n", newToGo-jitReport.newToGo)
	jitReport.newToGo = newToGo
	fmt.Printf("  jit: parked %d times as the runtime returned to its host, %d functions' code, %d put back as it was\n",
		st.Parkings-was.Parkings, st.Parked-was.Parked, st.Unparked-was.Unparked)
	fmt.Printf("  jit: %d comparisons and operators left to Go found no frame, %d of them past an operand's method\n",
		st.Unframed[0]-was.Unframed[0]+st.Unframed[1]-was.Unframed[1], st.Unframed[1]-was.Unframed[1])
	// What the tree of object layouts did over the benchmark, and what it has
	// kept: a program that keeps many more than it did is one that grows, which
	// jitdiff flags.
	sh := v.LiveShapes()
	ws := jitReport.shapes
	fmt.Printf("  shapes: objects given a layout of their own: %d too deep, %d past a fanout, %d dictionaries; %d layouts made, %d held at most; %d live, of %d KiB\n",
		sh.Depth-ws.Depth, sh.Fanout-ws.Fanout, sh.Dictionary-ws.Dictionary, sh.Made-ws.Made, sh.High, sh.Live, sh.LiveBytes>>10)
	// The layouts that came to have objects with their values apart, by
	// why, and what code relied on for the others: a layout relied on that
	// broke is code compiled again (jitdiff totals both a suite).
	fmt.Printf("  shapes: %d layouts with values apart from their objects: %d outgrown, %d reserved, %d made so, %d moved to\n",
		sh.Apart[0]-ws.Apart[0]+sh.Apart[1]-ws.Apart[1]+sh.Apart[2]-ws.Apart[2]+sh.Apart[3]-ws.Apart[3],
		sh.Apart[0]-ws.Apart[0], sh.Apart[1]-ws.Apart[1], sh.Apart[2]-ws.Apart[2], sh.Apart[3]-ws.Apart[3])
	relied, broken, direct, loaded := v.JITInsideCounts()
	wi := jitReport.inside
	fmt.Printf("  jit: %d layouts relied on for values inside their objects, %d of them broken; %d cases of properties compiled without the values' pointer, %d with it\n",
		relied-wi[0], broken-wi[1], direct-wi[2], loaded-wi[3])
	jitReport.inside = [4]uint64{relied, broken, direct, loaded}
	jitReport.shapes = sh
	jitReport.stats, jitReport.flushed = st, flushed
	jitReport.bridge = [3]uint64{ins, noCtx, goNoCtx}
	jIns, jFall, jAtt, jReg := v.JITInCounts()
	fmt.Printf("  jit: %d calls of code made by the handlers, %d left to Go, %d runs given a native context, %d times Go ran the callees' frames\n",
		jIns-jitReport.in[0], jFall-jitReport.in[1], jAtt-jitReport.in[2], jReg-jitReport.in[3])
	jitReport.in = [4]uint64{jIns, jFall, jAtt, jReg}
	lIns, lTails, lEnds := v.JITLinkCounts()
	fmt.Printf("  jit: %d native calls of code made by the handlers, %d of them calls in tail position, %d times Go ended the callees' frames\n",
		lIns+lTails-jitReport.link[0]-jitReport.link[1], lTails-jitReport.link[1], lEnds-jitReport.link[2])
	jitReport.link = [3]uint64{lIns, lTails, lEnds}
	if n := v.JITTailGiven(); n != jitReport.tailGiven {
		fmt.Printf("  jit: %d calls of built-ins in tail position deep in the stack made by Go, the frame given up\n", n-jitReport.tailGiven)
		jitReport.tailGiven = n
	}
	if made, calls, plain := v.JITCompareCounts(); made != jitReport.cmp[0] || calls != jitReport.cmp[1] || plain != jitReport.cmp[2] {
		fmt.Printf("  jit: %d comparisons and operators on objects made natively, %d calls of script for them, %d more finished by Go with no frame\n",
			made-jitReport.cmp[0], calls-jitReport.cmp[1], plain-jitReport.cmp[2])
		jitReport.cmp = [3]uint64{made, calls, plain}
	}
	if n := v.JITInlineDueNow(); n != jitReport.inlineDue {
		fmt.Printf("  jit: %d reopts: inlined callee leaves, due at once\n", n-jitReport.inlineDue)
		jitReport.inlineDue = n
	}
	if rb, _ := v.JITInRebinds(); rb != jitReport.rebinds {
		fmt.Printf("  jit: %d native contexts rebound natively to a later run of their level's code\n", rb-jitReport.rebinds)
		jitReport.rebinds = rb
	}
	inRefused := v.JITInRefusals()
	for _, k := range slices.Sorted(maps.Keys(inRefused)) {
		if d := inRefused[k] - jitReport.inRefused[k]; d != 0 {
			fmt.Printf("  jit: %d calls the handlers may make left to Go: %s\n", d, k)
		}
	}
	jitReport.inRefused = inRefused
	reportEntries(v)
	reportBaseline(v)
	// Register code's host exits by the register instruction Go ran
	// whole, the most first.
	rs := v.RegNativeStats()
	type hostOp struct {
		op string
		n  uint64
	}
	var ops []hostOp
	for k, n := range rs.HostOps {
		if d := n - jitReport.hostOps[k]; d != 0 {
			ops = append(ops, hostOp{k, d})
		}
	}
	jitReport.hostOps = rs.HostOps
	slices.SortFunc(ops, func(a, b hostOp) int { return cmp.Or(cmp.Compare(b.n, a.n), cmp.Compare(a.op, b.op)) })
	if len(ops) > 8 && !reportAll {
		ops = ops[:8]
	}
	if len(ops) != 0 {
		fmt.Printf("  jit: register host exits:")
		for _, o := range ops {
			fmt.Printf(" %s %d", o.op, o.n)
		}
		fmt.Println()
	}
	// Its calls of Go that may run script, by the register instruction
	// and what it called, the most first.
	ops = ops[:0]
	for k, n := range rs.GoCallOps {
		if d := n - jitReport.goCallOps[k]; d != 0 {
			ops = append(ops, hostOp{k, d})
		}
	}
	jitReport.goCallOps = rs.GoCallOps
	slices.SortFunc(ops, func(a, b hostOp) int { return cmp.Or(cmp.Compare(b.n, a.n), cmp.Compare(a.op, b.op)) })
	if len(ops) > 8 && !reportAll {
		ops = ops[:8]
	}
	if len(ops) != 0 {
		fmt.Printf("  jit: register calls of Go:")
		for _, o := range ops {
			fmt.Printf(" %s %d;", o.op, o.n)
		}
		fmt.Println()
	}
	// Its calls of Go from native callees' code, and the levels of native
	// calls Go found the code of: each such call's calling level, and the
	// levels it unwinds.
	if n := rs.NestedGoCalls - jitReport.nested; n != 0 {
		fmt.Printf("  jit: register calls of Go from native callees %d, levels found %d, put off %d, made for a read %d times\n",
			n, rs.Levels-jitReport.levels, rs.LevelsPutOff-jitReport.putOff, rs.LevelsMade-jitReport.levelsMade)
	}
	jitReport.nested, jitReport.levels, jitReport.levelsMade, jitReport.putOff = rs.NestedGoCalls, rs.Levels, rs.LevelsMade, rs.LevelsPutOff
	// Of its calls of Go, those of a function the code was compiled to
	// call natively at that instruction: a count that grows with the calls
	// is a site that misses its learned callee every time.
	if n := rs.LearnedGoCalls - jitReport.learnedCalls; n != 0 {
		fmt.Printf("  jit: register calls of Go of a callee the code had learned %d\n", n)
	}
	jitReport.learnedCalls = rs.LearnedGoCalls
	// The prunes of what calls learned of targets since gone, and the
	// entries they walked: a count that grows with the runs, not with what
	// is learned, is a prune made again of what has not changed.
	if n := rs.LearnedPrunes - jitReport.prunes; n != 0 {
		fmt.Printf("  jit: prunes of learned calls %d, entries walked %d\n", n, rs.LearnedPruneSteps-jitReport.pruneSteps)
	}
	jitReport.prunes, jitReport.pruneSteps = rs.LearnedPrunes, rs.LearnedPruneSteps
	// The built-ins' frames calls of Go from native code put off, and
	// those of them made for a read: a count made that grows with the
	// calls is a frame read at each call, which makes the frames put off
	// below it too.
	if n := rs.BuiltinFramesPutOff - jitReport.putOffBuiltins; n != 0 {
		fmt.Printf("  jit: built-ins' frames put off %d, made for a read %d\n", n, rs.BuiltinFramesMade-jitReport.madeBuiltins)
	}
	jitReport.putOffBuiltins, jitReport.madeBuiltins = rs.BuiltinFramesPutOff, rs.BuiltinFramesMade
	// The runs of register code that finished in the interpreter, by why
	// they ended there, where they left and in what function, the most
	// first.
	ops = ops[:0]
	for k, n := range rs.Ended {
		if d := n - jitReport.ended[k]; d != 0 {
			ops = append(ops, hostOp{k, d})
		}
	}
	jitReport.ended = rs.Ended
	slices.SortFunc(ops, func(a, b hostOp) int { return cmp.Or(cmp.Compare(b.n, a.n), cmp.Compare(a.op, b.op)) })
	if len(ops) > 8 && !reportAll {
		ops = ops[:8]
	}
	if len(ops) != 0 {
		fmt.Printf("  jit: register runs ended in the interpreter:")
		for _, o := range ops {
			fmt.Printf(" %s %d;", o.op, o.n)
		}
		fmt.Println()
	}
	// The calls its compiles asked to inline and did not, by why, then the
	// functions compiled with the most of them, by why.
	for _, m := range []struct {
		name     string
		now, was map[string]uint64
		top      int
	}{{"inline refusals", rs.InlineRefused, jitReport.inlineRefused, 0}, {"inline refusals by function", rs.InlineRefusedIn, jitReport.inlineRefusedIn, 8}} {
		ops = ops[:0]
		for k, n := range m.now {
			if d := n - m.was[k]; d != 0 {
				ops = append(ops, hostOp{k, d})
			}
		}
		slices.SortFunc(ops, func(a, b hostOp) int { return cmp.Or(cmp.Compare(b.n, a.n), cmp.Compare(a.op, b.op)) })
		if m.top != 0 && len(ops) > m.top && !reportAll {
			ops = ops[:m.top]
		}
		if len(ops) != 0 {
			fmt.Printf("  jit: %s:", m.name)
			for _, o := range ops {
				fmt.Printf(" %s %d;", strings.ReplaceAll(o.op, "\t", " in "), o.n)
			}
			fmt.Println()
		}
	}
	jitReport.inlineRefused, jitReport.inlineRefusedIn = rs.InlineRefused, rs.InlineRefusedIn
	var used, other []vm.JITFunction
	now, keys := reportFunctions(v.JITReport())
	for _, key := range keys {
		f := now[key]
		before, seen := jitReport.funcs[key]
		switch {
		case f.Status == "native" || f.Status == "slow":
			f.Native = countSince(f.Native, before.Native)
			f.Declined = countSince(f.Declined, before.Declined)
			if f.Native+f.Declined > 0 || !seen || before.Status != f.Status {
				f.Hosts = countSince(f.Hosts, before.Hosts)
				f.Guards = countSince(f.Guards, before.Guards)
				f.Ended = countSince(f.Ended, before.Ended)
				f.Takes = countSince(f.Takes, before.Takes)
				f.SlowJudged = countSince(f.SlowJudged, before.SlowJudged)
				used = append(used, f)
			}
		case !seen || before.Status != f.Status:
			other = append(other, f)
		}
	}
	jitReport.funcs = now
	slices.SortStableFunc(used, func(a, b vm.JITFunction) int {
		return cmp.Compare(b.Native+b.Declined, a.Native+a.Declined)
	})
	for i, f := range used {
		if i == 15 && !reportAll {
			fmt.Printf("    ... %d more compiled\n", len(used)-i)
			break
		}
		if reportAll {
			fmt.Printf("    %-8s %10d native %10d not entered %8d exits %10d go calls  %s:%d %s\n",
				f.Status, f.Native, f.Declined, f.Hosts+f.Guards+f.Ended, f.GoCalls, f.Script, f.Line, f.Name)
			if f.Takes+f.SlowJudged != 0 {
				// Its levels the bridge entered that Go took over, and its
				// code judged slow (vm.JITFunction).
				fmt.Printf("      %d taken over by Go, judged slow %d times  %s:%d %s\n", f.Takes, f.SlowJudged, f.Script, f.Line, f.Name)
			}
			continue
		}
		fmt.Printf("    %-8s %10d native %10d not entered %8d exits  %s:%d %s\n",
			f.Status, f.Native, f.Declined, f.Hosts+f.Guards+f.Ended, f.Script, f.Line, f.Name)
	}
	for _, f := range other {
		fmt.Printf("    %-8s %s:%d %s: %s\n", f.Status, f.Script, f.Line, f.Name, f.Reason)
	}
}

// reportCrashes prints the compiles that crashed since the last report
// (vm.Runtime's JITCrashes), apart from the refusals: a line of their
// count, "CRASHED", which jitdiff fails on, and a line for each function,
// tier and panic's message, with how many of its compiles crashed so
// since.
func reportCrashes(v *vm.Runtime) {
	n, list := v.JITCrashes()
	if n <= jitReport.crashes {
		return
	}
	fmt.Printf("  CRASHED: %d compiles\n", n-jitReport.crashes)
	if jitReport.crashCounts == nil {
		jitReport.crashCounts = map[string]int{}
	}
	for _, c := range list {
		at := "(no function)"
		if c.Name != "" {
			at = fmt.Sprintf("%s:%d %s", c.Script, c.Line, c.Name)
		}
		line := fmt.Sprintf("%s %s: %s", c.Tier, at, c.Message)
		if k := c.Count - jitReport.crashCounts[line]; k > 0 {
			fmt.Printf("    crashed  %s (%d)\n", line, k)
		}
		jitReport.crashCounts[line] = c.Count
	}
	jitReport.crashes = n
}

// reportFunctions are the functions of a JITReport by where they start
// and their names, in its order (keys): the functions of one source -- a
// script run again, a realm's copy -- summed, as one, and described by the
// busiest. Named by their line alone, the functions of a minified line --
// Box2D's, each "(anonymous)" -- had each been measured against another's
// counts at the last report, whichever the map met last.
func reportFunctions(fs []vm.JITFunction) (map[string]vm.JITFunction, []string) {
	now := map[string]vm.JITFunction{}
	var keys []string
	for _, f := range fs {
		key := fmt.Sprintf("%s:%d:%d %s", f.Script, f.Line, f.Column, f.Name)
		g, seen := now[key]
		if !seen {
			now[key] = f
			keys = append(keys, key)
			continue
		}
		if f.Native+f.Declined > g.Native+g.Declined {
			g.Status, g.Reason = f.Status, f.Reason
		}
		g.Native += f.Native
		g.Declined += f.Declined
		g.Hosts += f.Hosts
		g.Guards += f.Guards
		g.Ended += f.Ended
		g.GoCalls += f.GoCalls
		g.Work += f.Work
		g.Reopts += f.Reopts
		g.Takes += f.Takes
		g.SlowJudged += f.SlowJudged
		now[key] = g
	}
	return now, keys
}

// countSince is a function's count n since the last report, which counted
// before: all of n where it is less, the JIT having let go of what it
// learned of the function since and counted afresh (vm.JITFunction).
func countSince(n, before uint64) uint64 {
	if n < before {
		return n
	}
	return n - before
}

// tierCounts are the tier trace's counts since the last benchmark ended:
// compiles by what they were for, deoptimizations, and those of code
// younger than tierEarly invocations' worth.
var tierCounts struct {
	compiles map[string]int
	deopts   map[string]int
	early    int
	// byFunc and bySite count the deoptimizations of each function and
	// at each of its sites, an instruction of it or of a callee inlined
	// in it by its register pc, whose largest the report prints: each
	// deoptimization widens what it failed on, so that a site's are
	// bounded by how far it can widen. Both count from a function's first
	// deoptimization in what the JIT learned of it (JITTierEvent's Deopts
	// 1), so that runtimes made one after another -- ssr's FirstRender's
	// -- count apart.
	byFunc map[string]int
	bySite map[string]map[string]int
	// mostSite and mostAt are the largest of bySite's counts and its site,
	// kept as a function's counts begin again.
	mostSite int
	mostAt   string
	// top counts the deoptimizations at a site already at the top of its
	// ladder (JITTierEvent's Top), which none should be.
	top int
}

// tierEarly is V8's invocation_count_for_maglev_with_delay: a
// deoptimization of code that ran less is an early one.
const tierEarly = 600

// startTierTrace has the JIT write its tier trace to path, a line for each
// compile and each deoptimization, tab-separated: C or D, the function,
// the reason, its length, its invocations, then for a deoptimization the
// code's age and the budget before the next compile, both in invocations'
// worth, the function's deoptimizations and compiles so far, and last, for
// a compile, the bytes of bytecode it inlined of its callees, and for a
// deoptimization, the function whose instruction failed -- its own or a
// callee inlined in its code -- and that instruction's register pc, with
// "top" after them where the site was at the top of its ladder.
func startTierTrace(path string) {
	f, err := os.Create(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, "v8bench:", err)
		os.Exit(1)
	}
	w := bufio.NewWriter(f)
	tierCounts.compiles, tierCounts.deopts = map[string]int{}, map[string]int{}
	tierCounts.byFunc, tierCounts.bySite = map[string]int{}, map[string]map[string]int{}
	vm.JITCompileClock = v8bench.Clock
	vm.JITTierHook = func(e vm.JITTierEvent) {
		fn := fmt.Sprintf("%s %s:%d", e.Func.Name, e.Func.Script, e.Func.Line)
		kind, site := "C", ""
		if e.Deopt {
			kind = "D"
			tierCounts.deopts[e.Reason]++
			if e.Age < tierEarly {
				tierCounts.early++
			}
			site = fmt.Sprintf("\t%s %s:%d\t%d", e.At.Name, e.At.Script, e.At.Line, e.PC)
			if e.Top {
				site += "\ttop"
			}
			// A function by where it starts, which tells apart those of
			// one name on a line.
			key := fmt.Sprintf("%s:%d", fn, e.Func.Column)
			sites := tierCounts.bySite[key]
			if sites == nil || e.Deopts == 1 {
				sites = map[string]int{}
				tierCounts.bySite[key] = sites
			}
			tierCounts.byFunc[key] = max(tierCounts.byFunc[key], e.Deopts)
			if e.Top {
				tierCounts.top++
			}
			at := fmt.Sprintf("%s, %s:%d:%d at %d", key, e.At.Name, e.At.Line, e.At.Column, e.PC)
			if sites[at]++; sites[at] > tierCounts.mostSite {
				tierCounts.mostSite, tierCounts.mostAt = sites[at], at
			}
		} else {
			tierCounts.compiles[e.Reason]++
			site = fmt.Sprintf("\t%d", e.Inlined)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d\t%d\t%d\t%d\t%d%s\n", kind, fn,
			e.Reason, e.Length, e.Invocations, e.Age, e.Budget, e.Deopts, e.Compiles, site)
		// Flushed at each, as -jitcode's is.
		w.Flush()
	}
}

// reportGoroutineTimes prints, for -jittier or -jitreport, the runtime
// goroutine's part of the compiles since the last benchmark
// (vm.JITGoroutineTimes): what it spent on them, the background queue's
// waits by kind of job and the code taken back, and the background's
// callees.
func reportGoroutineTimes(r runtimeOf) {
	gt := hostaccess.VM(r.rt).TakeJITGoroutineTimes()
	notGathered := hostaccess.VM(r.rt).TakeJITNotGathered()
	ms := func(t time.Duration) float64 { return float64(t.Microseconds()) / 1e3 }
	each := func(t time.Duration, n int) float64 {
		if n == 0 {
			return 0
		}
		return float64(t.Microseconds()) / float64(n)
	}
	fmt.Printf("  jit tier: the runtime goroutine's part: %d compiles on the spot %.1f ms (%.0f us each); in the background %d prepared %.1f ms (%.0f us each), %d installed %.1f ms (%.0f us each), %d taken back %.1f ms, %d derived there when thrown away\n",
		gt.Spots, ms(gt.Spot), each(gt.Spot, gt.Spots), gt.Prepares, ms(gt.Prepared), each(gt.Prepared, gt.Prepares),
		gt.Installs, ms(gt.Installed), each(gt.Installed, gt.Installs), gt.TakeBacks, ms(gt.TakenBack), gt.FinishDerives)
	fmt.Printf("  jit tier: the background's queue, from the hand-over to the worker's start: %d functions' code %.1f ms (%.0f us each), %d loops' code %.1f ms (%.0f us each); %d taken back after %.1f ms (%.0f us each)\n",
		gt.QueuedFunctions, ms(gt.QueuedFunction), each(gt.QueuedFunction, gt.QueuedFunctions), gt.QueuedLoops, ms(gt.QueuedLoop), each(gt.QueuedLoop, gt.QueuedLoops),
		gt.TakeBacks, ms(gt.QueuedTakenBack), each(gt.QueuedTakenBack, gt.TakeBacks))
	fmt.Printf("  jit tier: the background's callees: %d gathered, %d taken, %d untaken whose learning the gather changed, %d asked anew on the goroutine; %d compiles missed one; inline sites asked on the goroutine: %d forwarder, %d parked, %d typed, %d sites, %d callees late\n",
		gt.GatheredCallees, gt.TakenCallees, gt.UntakenLearned, gt.NodesAskedAnew, gt.CalleeMisses, gt.EagerForwarders, gt.EagerParked, gt.EagerTyped, gt.EagerSites, gt.EagerLate)
	fmt.Printf("  jit tier: %d callees not inlined: not gathered\n", notGathered)
	missed := hostaccess.VM(r.rt).TakeJITSnapshotMisses()
	n := uint64(0)
	for _, c := range missed {
		n += c
	}
	fmt.Printf("  jit tier: %d background compiles built again on the goroutine: asked what their snapshot was not", n)
	for i, what := range slices.Sorted(maps.Keys(missed)) {
		fmt.Printf("%s %s %d", [2]string{":", ";"}[min(i, 1)], what, missed[what])
	}
	fmt.Println()
}

// reportTier prints, for -jittier, the compiles and deoptimizations since
// the last benchmark, by reason, and the runtime goroutine's part of the
// compiles (reportGoroutineTimes).
func reportTier(r runtimeOf) {
	if vm.JITTierHook == nil || tierCounts.compiles == nil {
		return
	}
	line := func(m map[string]int) (int, string) {
		keys := slices.Sorted(maps.Keys(m))
		total, s := 0, ""
		for _, k := range keys {
			total += m[k]
			s += fmt.Sprintf(" %s %d", k, m[k])
		}
		return total, s
	}
	n, cs := line(tierCounts.compiles)
	d, ds := line(tierCounts.deopts)
	fmt.Printf("  jit tier: %d compiles:%s\n", n, cs)
	fmt.Printf("  jit tier: %d deoptimizations, %d of code younger than %d invocations:%s\n", d, tierCounts.early, tierEarly, ds)
	reportGoroutineTimes(r)
	most := func(m map[string]int) (string, int) {
		k, n := "", 0
		for _, x := range slices.Sorted(maps.Keys(m)) {
			if m[x] > n {
				k, n = x, m[x]
			}
		}
		return k, n
	}
	if fn, n := most(tierCounts.byFunc); n > 0 {
		fmt.Printf("  jit tier: most deoptimizations of a function %d (%s), at a site %d (%s); %d at a site at its top\n", n, fn, tierCounts.mostSite, tierCounts.mostAt, tierCounts.top)
	}
	clear(tierCounts.compiles)
	clear(tierCounts.deopts)
	clear(tierCounts.byFunc)
	clear(tierCounts.bySite)
	tierCounts.early, tierCounts.mostSite, tierCounts.mostAt, tierCounts.top = 0, 0, "", 0
}

// reportBaseline prints what the baseline tier did since the last report:
// its compiles, their instructions, the share of them that it owns,
// code bytes an instruction, compile time an instruction, and where
// -jitbaselinecount counted them, the owned operations that missed
// most and whose instructions their handlers ran most.
func reportBaseline(v *vm.Runtime) {
	st := v.JITBaselineStats()
	was := jitReport.baseline
	jitReport.baseline = st
	type opCount struct {
		op string
		n  uint64
	}
	top := func(cur, old *[256]uint64) (all uint64, list []opCount) {
		for op := range 256 {
			if d := cur[op] - old[op]; d != 0 {
				all += d
				list = append(list, opCount{bytecode.ROp(op).String(), d})
			}
		}
		slices.SortFunc(list, func(a, b opCount) int { return cmp.Compare(b.n, a.n) })
		return all, list[:min(len(list), 12)]
	}
	var exits, wasExits [256]uint64
	for name, n := range v.NativeExits() {
		for op := range 256 {
			if bytecode.ROp(op).String() == name {
				exits[op] = uint64(n)
			}
		}
	}
	for name, n := range jitReport.exits {
		for op := range 256 {
			if bytecode.ROp(op).String() == name {
				wasExits[op] = uint64(n)
			}
		}
	}
	jitReport.exits = v.NativeExits()
	if all, list := top(&exits, &wasExits); all > 0 {
		fmt.Printf("  baseline: %d exits to Go: %v\n", all, list)
	}
	n, insns := st.Compiles-was.Compiles, st.Insns-was.Insns
	if n == 0 {
		return
	}
	took, bg := st.Time-was.Time, st.BgTime-was.BgTime
	fmt.Printf("  baseline: %d compiled, %d instructions, %.1f%% owned, holds %.2f MiB, %.1f bytes an instruction, %.3f µs an instruction (%.2f ms on the goroutine, %.2f ms in the background)\n",
		n, insns, 100*float64(st.Owned-was.Owned)/float64(max(insns, 1)), float64(st.Bytes)/(1<<20),
		float64(st.Bytes)/float64(max(st.Insns, 1)), (took+bg).Seconds()*1e6/float64(max(insns, 1)),
		took.Seconds()*1e3, bg.Seconds()*1e3)
	fmt.Printf("  baseline: %d budget checks, %d compiles in the background, %d zone growths, %d buffers outgrown into the heap\n", st.Dues-was.Dues, st.BgCompiles-was.BgCompiles, st.ZoneGrows-was.ZoneGrows, st.Outgrown-was.Outgrown)
	var ph [4]float64
	for i := range ph {
		ph[i] = (st.Phases[i] - was.Phases[i]).Seconds() * 1e6 / float64(max(insns, 1))
	}
	fmt.Printf("  baseline: on the goroutine, µs an instruction: input %.3f, compile %.3f, place %.3f, install %.3f\n", ph[0], ph[1], ph[2], ph[3])
	if all, list := top(&st.Misses, &was.Misses); all > 0 {
		fmt.Printf("  baseline: %d misses into handlers: %v\n", all, list)
	}
	if all, list := top(&st.HandlerRuns, &was.HandlerRuns); all > 0 {
		fmt.Printf("  baseline: %d instructions run by their handlers: %v\n", all, list)
	}
	if d := st.EntryFails - was.EntryFails; d > 0 {
		fmt.Printf("  baseline: %d entries whose held slots met no number, run by their handlers\n", d)
	}
}

// baselineSwitches sets the baseline tier's switches from the flags,
// before a runtime is made, which reads them.
func baselineSwitches() {
	vm.JITBaselineFirst = *blFlag
	vm.JITBaselineTier = *blOnlyFlag
	vm.JITBaselineOnly = *blOnlyFlag || *noOptFlag
}

// reportEntries prints, since the last report, Go's entries of optimized
// code by where they came from (JITGoEntries), the levels the handlers'
// bridge entered that Go took over (JITBridgeTakes), the runs Go entered
// that the native loop drove (JITLoopRuns), the levels Go unwound that ran
// as frames of the native loop (JITUnwoundLevels), those it entered with
// no loop (JITLoopUnneeded), and the code judged
// slow (JITSlowJudged): the crossings of Go between native frames.
func reportEntries(v *vm.Runtime) {
	entries := v.JITGoEntries()
	var parts []string
	var total uint64
	for _, k := range slices.Sorted(maps.Keys(entries)) {
		if d := entries[k] - jitReport.goEntries[k]; d != 0 {
			parts = append(parts, fmt.Sprintf("%s %d", k, d))
			total += d
		}
	}
	jitReport.goEntries = entries
	fmt.Printf("  jit: %d entries of optimized code by Go: %s\n", total, strings.Join(parts, "; "))
	atCall, atExit := v.JITBridgeTakes()
	loopRuns := v.JITLoopRuns()
	fmt.Printf("  jit: levels the bridge entered taken over by Go: %d at a call of Go, %d at an exit; %d runs Go entered driven by the native loop\n",
		atCall-jitReport.takes[0], atExit-jitReport.takes[1], loopRuns-jitReport.loopRuns)
	jitReport.takes = [2]uint64{atCall, atExit}
	jitReport.loopRuns = loopRuns
	by := v.JITLoopRunsBy()
	parts = parts[:0]
	for _, k := range slices.Sorted(maps.Keys(by)) {
		if d := by[k] - jitReport.loopRunsBy[k]; d != 0 {
			parts = append(parts, fmt.Sprintf("%s %d", k, d))
		}
	}
	jitReport.loopRunsBy = by
	fmt.Printf("  jit: runs in a native loop of their own, by kind: %s\n", strings.Join(parts, "; "))
	finished, resumed := v.JITUnwoundLevels()
	fmt.Printf("  jit: levels Go unwound run as frames of the native loop: %d finished, %d resumed\n",
		finished-jitReport.unwound[0], resumed-jitReport.unwound[1])
	jitReport.unwound = [2]uint64{finished, resumed}
	unlooped := v.JITLoopUnneeded()
	fmt.Printf("  jit: runs Go entered with no loop: %d\n", unlooped-jitReport.unlooped)
	jitReport.unlooped = unlooped
	byStretches, byCallers := v.JITSlowJudged()
	fmt.Printf("  jit: code judged slow: %d times by its stretches, %d by its native callers' calls of Go\n",
		byStretches-jitReport.judged[0], byCallers-jitReport.judged[1])
	jitReport.judged = [2]uint64{byStretches, byCallers}
	unnamed, noEntry := v.JITUnnamedLevels(), v.JITNoEntryRefusals()
	fmt.Printf("  jit: native calls' contexts read that named no code of theirs: %d; compiles refused a call whose callee may have no call entry: %d\n",
		unnamed-jitReport.unnamed, noEntry-jitReport.noEntry)
	jitReport.unnamed, jitReport.noEntry = unnamed, noEntry
}
