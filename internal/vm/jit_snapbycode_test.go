//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// A call's derivation learns by its code a closure of a function the call
// learned another closure of by its object (callTargets'
// jitLearnedByCode), or appends one learned so, and its last loop asks the
// facts of each entry's target, of no object for one learned by its code.
// The gather takes them, of every closure the learning may name: where it
// had not, the derivation panicked that it met a target its gather did
// not take (feedback, own); where it answers, it answers as the asking on
// the runtime's goroutine does.
//
//   - feedback: the call's feedback holds the other closure, its code
//     refused, beside the cache's function: the entry is learned by its
//     code and its target asked, which the gather takes of no object.
//   - cache: the call's cache holds the other closure, which it calls by
//     its code: the entry is learned so, and the last loop finds the call
//     by its code made already, asking nothing.
//   - appended: the function learned the closure's function by its code at
//     another call, and this call's cache holds a closure of it: the
//     entry appended by its code finds the call made already too.
//   - own: the call's feedback holds a closure of the function by its code
//     and of no object, its code refused: the entry is learned by its code
//     keeping its own closure, whose target is asked of no object, which
//     the gather takes too.
func TestJITSnapshotLearnsByCode(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, from := range []string{"feedback", "cache", "appended", "own"} {
		t.Run(from, func(t *testing.T) {
			t.Parallel()
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.SetJITBackground(false)
			r.jitState().unavailable = true
			// fs[0] and fs[1]: closures of one arrow, of the same code,
			// environment and realm. A call's cache holds the last closure
			// it called; its feedback, the closures the interpreter met
			// once its cache held another.
			src := `function rd(f, g) { var s = 0; for (var k = 0; k < 2; k++) { s += f(); s += g(); } return s; }
var fs = []; for (var i = 0; i < 2; i++) fs.push(() => 7);
var other = function () { return 8; };
`
			switch from {
			case "feedback", "own":
				// f's cache holds other; its feedback is written below.
				src += "fs[1](); rd(other, other);"
			default:
				src += "rd(fs[1], other);"
			}
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			r.jitState().unavailable = false
			rd := jitGlobalClosureForTest(r, "rd")
			arr := r.global.getOwn(r.atoms.intern("fs")).value().Object()
			v0, _ := r.GetProp(Obj(arr), r.Intern("0"))
			v1, _ := r.GetProp(Obj(arr), r.Intern("1"))
			o0, o1 := v0.Object(), v1.Object()
			cl0, cl1 := o0.fn().closure, o1.fn().closure
			if !jitWeakClosureOf(cl0).sameCode(cl1) {
				t.Fatal("the two closures are not of one code, environment and realm")
			}
			if from == "feedback" || from == "own" {
				// Its code refused: no call of it is native, by its object
				// or by its code.
				cl1.closureCode.jitRegRefused = true
			}
			c := r.regOf(rd)
			var rpcs []int
			for i, w := range c.rc.Code {
				if w.Op() == bytecode.RCallW {
					rpcs = append(rpcs, i)
				}
			}
			if len(rpcs) != 2 {
				t.Fatalf("rd has %d calls, want 2", len(rpcs))
			}
			if from == "feedback" || from == "own" {
				// What the feedback keeps of fs[1], a second closure of the
				// function it met (jitCallFeed's addTarget), as either
				// table of handlers writes it: with its object, or, own,
				// of no object, the object died.
				site := int(c.rc.Code[rpcs[0]].C())
				if site >= len(rd.jitCallFB) {
					rd.jitCallFB = make([]jitCallFeed, c.rc.CallSites)
				}
				x := jitCallTarget{cl: jitWeakClosureOf(cl1), tmpl: jitTemplateOf(cl1), byCode: true}
				if from == "feedback" {
					x.obj = jitWeakObjOf(o1)
				}
				fb := &rd.jitCallFB[site]
				fb.targets = append(fb.targets, x)
			}
			// What the function learned before: fs[0] by its object at
			// f's call, or by its code at g's.
			learned := func() []jitInline {
				x := jitLearn(int32(rpcs[0]), cl0, o0)
				if from == "appended" {
					x = jitLearn(int32(rpcs[1]), cl0, o0)
					x.byCode = true
				}
				return []jitInline{x}
			}
			l := r.jitState().regLearnedOf(r.jitRegKeyOf(rd))
			if l.jitLearned == nil {
				l.jitLearned = &jitLearned{}
			}
			l.nativeCalls = learned()
			var j *jitRegJob
			func() {
				defer func() {
					if v := recover(); v != nil {
						t.Fatalf("the snapshot: %v", v)
					}
				}()
				j = jitRegJobForTest(t, r, rd)
			}()
			defer jit.PutWorkspace(j.w)
			s := j.snap.s
			tg := &s.d.calls.tg
			if !tg.gathered {
				t.Fatalf("the calls' targets were asked at the gather (eager %d), not derived", tg.eagerWhy)
			}
			show := func(sites []ssa.CallSite) string {
				var b strings.Builder
				for _, site := range sites {
					fmt.Fprintf(&b, "[fs[1]'s object %v, closure %v, by its code %v] ", site.Callee == uintptr(unsafe.Pointer(o1)),
						site.Closure == uintptr(unsafe.Pointer(cl1)), site.ByCode != 0)
				}
				return b.String()
			}
			var pcs []int
			for pc, op := range s.ops {
				if jitSnapAsks[op]&(1<<snapNativeCalls) != 0 {
					pcs = append(pcs, pc)
				}
			}
			got := map[int]string{}
			func() {
				defer func() {
					if v := recover(); v != nil {
						t.Fatalf("the derivation: %v", v)
					}
				}()
				for _, pc := range pcs {
					got[pc] = show(j.snap.NativeCalls(pc))
				}
			}()
			// The derivation learned the arrow by its code at f's call, in
			// place or appended: fs[1], or fs[0] where the feedback's
			// closure has no object.
			want := cl1
			if from == "own" {
				want = cl0
			}
			byCode := false
			for i := range tg.learned.nativeCalls {
				if x := &tg.learned.nativeCalls[i]; int(x.pc) == rpcs[0] && x.byCode && x.closure() == want {
					byCode = true
				}
			}
			if !byCode {
				t.Fatal("the derivation did not learn the arrow by its code at f's call")
			}
			if _, taken := tg.factsFor(jitTargetKey{nil, want, want.reg}); !taken {
				t.Error("the gather did not take the facts of the closure learned by its code of no object")
			}
			// The asking's, of the same learning, on the runtime's
			// goroutine.
			l.nativeCalls = learned()
			r.jitRegSeenFeedback(rd, c)
			rf := r.jitRegFeedbackFor(rd, j.p)
			for _, pc := range pcs {
				if want := show(rf.NativeCalls(pc)); got[pc] != want {
					t.Errorf("NativeCalls(%d): derived %s, asked %s", pc, got[pc], want)
				}
			}
		})
	}
}
