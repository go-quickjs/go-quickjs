//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"testing"

	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// A register compile's feedback answers each question the same whichever
// of them the builder asks first: a call's Inline, InlineTargets and
// NativeCalls, and Resumed after it. The questions learn as they go --
// a call's targets are appended to the learning as they are found
// (callTargets) -- and Resumed after a call of the function itself had
// answered from the calls the learning held at its first ask, so that a
// call whose questions came later, or were left out, was no call of
// itself: an entry after a cold recursive call was there or not by
// whether the plan had asked the call's Inline, and a plan that skips the
// asks of cold calls built other code. Two runtimes alike, asked in two
// orders, answer alike.
func TestJITFeedbackAnswersInAnyOrder(t *testing.T) {
	// Serial: the collector's percent. A cycle within a runtime's run
	// empties its sites' records of what they called
	// (releaseRegCallsAtCycle), so that one of the two would have learned
	// less than the other, whatever the order.
	holdCollector(t)
	nativeSettled()
	src := `
		function Box(v) { this.v = v }
		Box.prototype.get = function () { return this.v }
		function Pair(v) { this.v = v; this.w = 1 }
		Pair.prototype.get = function () { return this.v + this.w }
		function leaf(x) { return x + 1 }
		function walk(n, deep, o) {
			let t = 0
			for (let i = 0; i < n; i++) t += leaf(i) + o.get()
			if (deep) return walk(n - 1, false, o) + 1
			return t
		}
		var a = new Box(1), b = new Pair(2)
		for (var k = 0; k < 30; k++) walk(10, false, k % 2 ? a : b)
	`
	answers := func(reverse bool) []string {
		r := newTestRuntime(t, Config{})
		t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
		if _, err := r.Run(compileForTest(t, src)); err != nil {
			t.Fatal(err)
		}
		cl := jitGlobalClosureForTest(r, "walk")
		p, err := jitcompile.LowerReg(cl.fn.RegCode(), cl.fn)
		if err != nil {
			t.Fatal(err)
		}
		f := r.jitRegFeedbackFor(cl, p)
		var out []string
		calls := func(pc int) {
			if p.Code[pc].Op != ir.Host {
				return
			}
			kinds := []string{"Inline", "InlineTargets", "NativeCalls"}
			if reverse {
				slices.Reverse(kinds)
			}
			for _, k := range kinds {
				switch k {
				case "Inline":
					site, ok := f.Inline(pc)
					out = append(out, fmt.Sprintf("%d Inline %v %d %d", pc, ok, site.Size, site.Argc))
				case "InlineTargets":
					s := ""
					for _, x := range f.InlineTargets(pc) {
						s += fmt.Sprintf(" %v/%d", x.Program != nil, x.Size)
					}
					out = append(out, fmt.Sprintf("%d InlineTargets%s", pc, s))
				case "NativeCalls":
					s := ""
					for _, x := range f.NativeCalls(pc) {
						s += fmt.Sprintf(" %d/%d/%v/%d/%v", x.Go, x.Argc, x.Method, x.Window, x.Callee != 0)
					}
					out = append(out, fmt.Sprintf("%d NativeCalls%s", pc, s))
				}
			}
		}
		resumed := func() {
			for rpc := range len(cl.fn.RegCode().Code) {
				out = append(out, fmt.Sprintf("%d Resumed %v", rpc, f.Resumed(rpc)))
			}
		}
		if reverse {
			resumed()
			for pc := len(p.Code) - 1; pc >= 0; pc-- {
				calls(pc)
			}
		} else {
			for pc := range p.Code {
				calls(pc)
			}
			resumed()
		}
		slices.Sort(out)
		return out
	}
	first, last := answers(false), answers(true)
	if len(first) != len(last) {
		t.Fatalf("%d answers, against %d", len(first), len(last))
	}
	self := false
	for i := range first {
		if first[i] != last[i] {
			t.Errorf("asked first %q, last %q", first[i], last[i])
		}
	}
	// The premise: an entry after walk's call of itself, which the
	// interpreter never made.
	for _, a := range first {
		if len(a) > 12 && a[len(a)-12:] == "Resumed true" {
			self = true
		}
	}
	if !self {
		t.Errorf("no Resumed after walk's call of itself")
	}
}
