//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"math"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// Call frequency for register code, as V8's feedback has it, which V8's
// inliner orders its candidates by and cuts them at
// (ssa.FrequencyFeedback): how often a call site calls for each run of its
// function. The feedback dispatcher counts it
// (internal/vm/internal/nativegen, feedback.go), the dispatcher of a
// runtime that runs the JIT, into its function's closure's code's
// jitRegCounts -- slot 0 its runs, ended by a return the interpreter
// makes or by a call in tail position that gave its frame up (regTickTail),
// slot 1+C the calls made at call site C, counted as the call
// instruction runs -- and nothing else counts: a runtime without the JIT
// runs the plain dispatcher, and native code counts neither its calls nor
// its returns, as V8's optimized code counts none. A run on-stack
// replacement takes into native code ends at a return of the
// interpreter's (jitRegLoop), and counts.

// jitCountsEnough is how many of a function's runs are counted before its
// frequencies are known (Frequency): the fewest in which a call made at
// V8's minimum frequency (ssa.MinInliningFrequency, 0.05) is made at least
// once 19 times in 20, 59 runs, so that a call counted none of the times is
// cold. A function compiled after fewer -- by on-stack replacement at a
// long loop, its first runs, or for a native caller -- has its calls
// ordered as before they were counted (ssa's inlineCandidate). V8's optimizing
// compiler reads its feedback after its tier-up budget, rarely so few.
var jitCountsEnough = uint32(math.Ceil(math.Log(0.05) / math.Log(1-ssa.MinInliningFrequency)))

// newRegCallsCounted is newRegCalls with, where the runtime runs the JIT,
// the counts of cc's calls and runs (jitRegCountsMake): what a first call
// makes of its function's caches (regCallsMake) in one call, as a build
// without the JIT makes them.
//
//go:noinline
func (r *Runtime) newRegCallsCounted(cc *closureCode, n int) []regCallCache {
	calls := r.newRegCalls(cc, n)
	r.jitRegCountsMake(cc, n)
	return calls
}

// jitCountDeep, the top bit of a call site's count (jitRegCounts), says a
// call in tail position there arrived where the stack was deep, where the
// interpreter gives the caller's frame up: set by the native handlers --
// the feedback dispatcher's own part of tail_call_w and tail_call_method_w
// (nativegen's feedbackDeep), and the owned variant's giving up, baseline
// code's (tailTo) -- and read as the site's feedback (jitCallFeedOf's
// jitFeedDeep), which Go's own giving up sets itself (regTailRan). Every
// reader of a site's count of calls takes it off (jitCallFrequency,
// jitRegUncount). No count reaches it: each tier adds one a call and Go
// takes one back only from a count above none, and 2^63 calls at one site
// are some 290 years at a billion a second.
const jitCountDeep = 1 << 63

// jitRegCountsMake makes cc's counts for its register code's calls sites
// sites calls, where the runtime runs the JIT: from its call sites' first
// caches on, both its calls and its runs.
func (r *Runtime) jitRegCountsMake(cc *closureCode, sites int) {
	if r.jitEnabled && cc.jitRegCounts == nil {
		cc.jitRegCounts = make([]uint64, 1+sites)
	}
}

// jitRegUncount takes back the call the feedback dispatcher counted at
// cc's call site site, where Go has the call handler make the call again
// rather than make it (nativeCallMiss): the dispatcher counts a call as
// it dispatches its instruction, and the instruction dispatched again
// counts it again. A count made before cc had its counts is none to take
// back.
func (cc *closureCode) jitRegUncount(site int) {
	if c := cc.jitRegCounts; 1+site < len(c) && c[1+site]&^jitCountDeep != 0 {
		c[1+site]--
	}
}

// jitRegUnrun takes back the run of cc's function a call in tail position
// counted as ended (regTickTail), where Go made the call for native code
// (regWhole) by the Go handler rather than the feedback dispatcher: the
// call uncounted at its site, as native code counts none, so is the run it
// ended. Counted, each such run lowered every call frequency of the
// function -- a strict recursion's return inc(v), left to Go deep in the
// stack, counted its call of inc once in fifty runs and stopped inlining
// it.
func (r *Runtime) jitRegUnrun(cc *closureCode) {
	if c := cc.jitRegCounts; regNativeBuilt && r.runNative && len(c) != 0 && c[0] != 0 {
		c[0]--
	}
}

// Frequency is ssa.FrequencyFeedback's: how often the call at pc, a call
// of the program's register code's, is made for each run of its function,
// from what the feedback dispatcher counted (jitRegCounts), once it has
// counted jitCountsEnough runs. Not a leaf's, whose calls the call path
// answers without a frame and so without its returns; nor a generator's or
// an async function's, whose runs end at suspensions as well; nor a
// construction's, which Go makes.
func (f *jitRegFeedback) Frequency(pc int) (float64, bool) {
	return f.native().frequency(pc)
}

// jitCallFrequency is how often the call at register pc rpc of rc, its
// function's register code whose counts (jitRegCounts) are counts, is made
// for each run of the function: the calls counted at its site over the
// runs counted, V8's call frequency (FeedbackNexus::ComputeCallFrequency,
// call_count / invocation_count) -- once jitCountsEnough runs are counted,
// a minimum of ours (V8's has none, 0 for no invocations); false before,
// or for an instruction that is no call of a function. The one answer to
// how often a site calls, the inliner's (Frequency) and native callers'
// compile of a callee (jitRegCalledOften) alike.
func jitCallFrequency(counts []uint64, rc *bytecode.RegCode, rpc int) (float64, bool) {
	if len(counts) == 0 || counts[0] < uint64(jitCountsEnough) || rpc < 0 || rpc >= len(rc.Code) {
		return 0, false
	}
	w := rc.Code[rpc]
	switch w.Op() {
	case bytecode.RCallW, bytecode.RCallMW, bytecode.RCallWT, bytecode.RCallMWT:
	default:
		return 0, false
	}
	if 1+int(w.C()) >= len(counts) {
		return 0, false
	}
	return float64(counts[1+int(w.C())]&^jitCountDeep) / float64(counts[0]), true
}

// jitFramed reports whether the interpreter counts every call of x's
// callee it makes (jitRegCounts): a function of the script's, called with
// a frame of its own, through Function.prototype.call too, or a pure body
// or a forwarding constructor, which the call path answers without one
// where it can -- not another body the call path may answer without one
// (bytecode.LeafKind).
func jitFramed(x jitInline) bool {
	cl := x.closure()
	return cl != nil && jitCountedCallee(cl)
}

// jitCountedCallee reports whether the interpreter counts every call of
// cl's function it makes (jitFramed).
func jitCountedCallee(cl *closure) bool {
	switch leafKind(cl) {
	case bytecode.LeafNone, bytecode.LeafPure, bytecode.LeafForward:
		return true
	}
	return false
}
