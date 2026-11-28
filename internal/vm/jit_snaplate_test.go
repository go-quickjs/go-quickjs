//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// A build makes the feedback of a callee only where it inlines it
// (ssa.InlineSite's Late, jitLateCallee): of a function calling six
// callees, each too long for the budget to hold more than three, the
// build from the live feedback makes as many callees' feedback as it
// inlines, and the build from a snapshot derives as many callees'
// snapshots. Each answer had made its callee's feedback, or derived its
// snapshot on the worker, the budget's or not: six of them.
func TestJITInlineFeedbackOnlyWhereInlined(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var src strings.Builder
	const callees = 6
	for i := range callees {
		fmt.Fprintf(&src, "function c%d(o) {\n", i)
		for k := range 12 {
			fmt.Fprintf(&src, "\to.a%d = o.b%d + o.c%d * %d;\n", k, k, k, i+2)
		}
		src.WriteString("\treturn o.a0\n}\n")
	}
	src.WriteString("function drive(o, n) {\n\tlet s = 0\n\tfor (let i = 0; i < n; i++) {\n")
	for i := range callees {
		fmt.Fprintf(&src, "\t\ts += c%d(o)\n", i)
	}
	src.WriteString("\t}\n\treturn s\n}\nconst o = {}\nfor (let k = 0; k < 12; k++) { o['a' + k] = k; o['b' + k] = k; o['c' + k] = k }\n" +
		"for (let k = 0; k < 30; k++) drive(o, 50)\n")
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitState().unavailable = true
	if _, err := r.Run(compileForTest(t, src.String())); err != nil {
		t.Fatal(err)
	}
	r.jitState().unavailable = false
	for i := range callees {
		// The premise: none small, and three at most within the budget.
		cl := jitGlobalClosureForTest(r, fmt.Sprintf("c%d", i))
		if n := compile.InlineSize(r.regOf(cl).rc); n <= 30 || n*12*4 <= ssa.MaxInlineTotal*10 || n > ssa.MaxInline {
			t.Fatalf("c%d is %d bytes", i, n)
		}
	}
	cl := jitGlobalClosureForTest(r, "drive")
	j := jitRegJobForTest(t, r, cl)
	defer jit.PutWorkspace(j.w)
	inlined := func(fb ssa.Feedback) int {
		w := jit.GetWorkspace()
		defer jit.PutWorkspace(w)
		f, err := ssa.BuildIn(&w.SSA, j.p, fb)
		if err != nil {
			t.Fatal(err)
		}
		var cls []uintptr
		for _, c := range f.Inlined {
			if !slices.Contains(cls, c) {
				cls = append(cls, c)
			}
		}
		return len(cls)
	}

	live := r.jitRegFeedbackFor(cl, j.p)
	n := inlined(live)
	if n == 0 || n >= callees {
		t.Fatalf("the build inlined %d of %d callees", n, callees)
	}
	if made := len(live.fb.regCallees); made != n {
		t.Errorf("the build from the feedback made %d callees' feedback, inlining %d", made, n)
	}

	if got := inlined(j.snap); got != n {
		t.Fatalf("the build from the snapshot inlined %d callees, from the feedback %d", got, n)
	}
	w := j.snap.s.d.walk
	if w == nil || w.eager != jitWalkDerived {
		t.Fatal("the snapshot's inline sites were asked on the goroutine")
	}
	derived := 0
	for _, x := range w.order {
		if x.decided {
			derived++
		}
	}
	if derived != n {
		t.Errorf("the build from the snapshot derived %d callees' snapshots, inlining %d", derived, n)
	}
}

// A compile whose inline sites are asked on the runtime's goroutine
// (walkEager: a forwarder inlined with its call's arguments, a callee
// parked, typed code) has every callee of each answer a snapshot of its
// own (nestReg), the targets of a call of several (InlineTargets) among
// them: their feedback had been the live one, which the build on the
// worker asked of the runtime's state while the script ran.
func TestJITSnapshotEagerTargetsNested(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
function A() {}
A.prototype.m = function (x) { return x + 1 }
function B() {}
B.prototype.m = function (x) { return x + 2 }
function drive(n) {
	let s = 0
	const os = [new A(), new B()]
	for (let i = 0; i < n; i++) s += os[i & 1].m(i)
	return s
}
for (let k = 0; k < 30; k++) drive(100)
`
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitState().unavailable = true
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	r.jitState().unavailable = false
	j := jitRegJobForTest(t, r, jitGlobalClosureForTest(r, "drive"))
	defer jit.PutWorkspace(j.w)
	// The asking of a call's targets on the goroutine, at the call, as the
	// walk asks every PC where it meets what a worker cannot decide.
	live := r.jitRegFeedbackFor(j.cl, j.p)
	at := -1
	for pc := range j.p.Code {
		if live.InlineTargets(pc) != nil {
			at = pc
		}
	}
	if at < 0 {
		t.Fatal("no call of several inlines its targets")
	}
	s := j.snap.s
	s.a.InlineTargets = jitSnapTable[jitSnapAnsInlineTargets]{}
	jitRegSnapAskInlineTargets(s, live, at)
	sites := 0
	e := s.a.InlineTargets.find(int64(at))
	if e == nil || !e.answered {
		t.Fatal("no answer kept")
	}
	for _, site := range e.v.r0 {
		sites++
		if _, ok := site.Feedback.(*jitRegSnapshot); !ok || site.Late != nil {
			t.Errorf("a target's feedback is %T, its late %T", site.Feedback, site.Late)
		}
	}
	if live.InlineTargets(at)[0].Late == nil {
		t.Error("the feedback's own answer was changed")
	}
	if sites < 2 {
		t.Fatalf("%d targets answered", sites)
	}
}
