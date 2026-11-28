//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"reflect"
	"strings"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// A node of a snapshot's walk holds what a build reads of it and no more:
// its methods' tables made at their first answers, a pointer each until
// then; a call's targets as many as were found, in a run of their own; and
// what a compile's snapshots keep once (jitSnapRoot) the root's alone. Each
// had been fixed in the node, 5,936 bytes of its snapshot and 2,448 a
// call, most of them empty: Typescript's first run in the background had
// allocated 49 of its snapshots' 81 MB so. A size past the one recorded
// here is a node grown back: what it adds is to be made where it is read.
func TestJITSnapshotNodeSize(t *testing.T) {
	ptr := unsafe.Sizeof(uintptr(0))
	if got, want := unsafe.Sizeof(jitSnapAnswers{}), uintptr(len(jitSnapNames))*ptr; got != want {
		t.Errorf("a snapshot's answers are %d bytes, want a pointer a method, %d", got, want)
	}
	for _, c := range []struct {
		name      string
		got, most uintptr
	}{
		{"jitSnapshot", unsafe.Sizeof(jitSnapshot{}), 2800},
		{"jitSnapData", unsafe.Sizeof(jitSnapData{}), 2160},
		{"jitKeptTargets", unsafe.Sizeof(jitKeptTargets{}), 20},
		{"jitInlineData", unsafe.Sizeof(jitInlineData{}), 136},
		{"jitCallsData", unsafe.Sizeof(jitCallsData{}), 712},
	} {
		if c.got > c.most {
			t.Errorf("%s is %d bytes, more than the %d recorded", c.name, c.got, c.most)
		}
	}
}

// A compile's snapshot, which a worker builds from while the script runs,
// holds nothing of the runtime's that the runtime writes meanwhile: its
// answers name snapshots of the compile, never a feedback (b4dad1514: a
// call of several functions had its targets' feedback the live one); a
// node's calls' targets are a list of its own, not the room the runtime
// finds them in, which its next compile's walk writes (keptFound); and its
// realm's built-ins are its root's copy. A build from it after another
// compile's snapshot is the build from it at once.
func TestJITSnapshotHoldsNoLiveFeedback(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
function A() { this.v = 1 }
A.prototype.m = function (x) { return x + this.v }
function B() { this.v = 2 }
B.prototype.m = function (x) { return x * this.v }
function add(a, b) { return a + b }
function twice(x) { return add(x, x) }
function drive(n) {
	let s = 0
	const os = [new A(), new B()]
	for (let i = 0; i < n; i++) s += os[i & 1].m(i) + twice(i) + Math.max(i, 3)
	return s
}
function other(n) {
	let s = 0
	for (let i = 0; i < n; i++) s = add(s, twice(i))
	return s
}
for (let k = 0; k < 30; k++) { drive(100); other(100) }
`
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitState().unavailable = true
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	r.jitState().unavailable = false
	drive := jitGlobalClosureForTest(r, "drive")

	first := jitRegJobForTest(t, r, drive)
	defer jit.PutWorkspace(first.w)
	root := first.snap.s
	if root.walk == nil || root.walk.eager != jitWalkDerived {
		t.Fatal("the snapshot's inline sites were asked on the goroutine")
	}
	nodes, targets := 0, 0
	room := r.jit.keptFound[:cap(r.jit.keptFound)]
	for _, c := range root.nodes {
		if c != root {
			nodes++
			if c.jitSnapRoot != nil {
				t.Errorf("%s: a node has a root's data", c.fb.fn.Name)
			}
		}
		if d := &c.d.calls; d.gathered && d.realm != &root.realmFns {
			t.Errorf("%s: its realm's built-ins are not its root's", c.fb.fn.Name)
		}
		if tg := &c.d.calls.tg; tg.gathered && tg.realm != &root.callRealm {
			t.Errorf("%s: its calls' realm is not its root's", c.fb.fn.Name)
		}
		kt := c.d.inline.keptTargets
		targets += len(kt)
		if len(kt) > 0 && len(room) > 0 {
			at := uintptr(unsafe.Pointer(&kt[0]))
			lo := uintptr(unsafe.Pointer(&room[0]))
			if at >= lo && at < lo+uintptr(len(room))*unsafe.Sizeof(room[0]) {
				t.Errorf("%s: its calls' targets are the runtime's room", c.fb.fn.Name)
			}
		}
	}
	if nodes == 0 || targets == 0 {
		t.Fatalf("%d nodes, %d targets kept: want callees walked", nodes, targets)
	}
	for _, c := range append([]*jitSnapshot{root}, mapValues(root.callees)...) {
		jitSnapNoFeedbackForTest(t, c.fb.fn.Name, reflect.ValueOf(&c.a).Elem(), map[uintptr]bool{})
	}

	// Another compile's snapshot, its walk in the runtime's room, before
	// the first is built; and the same function's built at once.
	other := jitRegJobForTest(t, r, jitGlobalClosureForTest(r, "other"))
	jit.PutWorkspace(other.w)
	for i := range r.jit.keptFound[:cap(r.jit.keptFound)] {
		// What the room held, scribbled: the next compile's walk writes it.
		r.jit.keptFound[:cap(r.jit.keptFound)][i] = jitKeptTarget{}
	}
	got := jitSnapBuildForTest(t, first, first.snap)
	again := jitRegJobForTest(t, r, drive)
	defer jit.PutWorkspace(again.w)
	if want := jitSnapBuildForTest(t, again, again.snap); got != want {
		t.Errorf("built after another compile's snapshot:\n%s\nbuilt at once:\n%s", got, want)
	}

	// The inline sites asked on the runtime's goroutine, as a compile asks
	// them where its walk meets what a worker cannot decide (walkEager):
	// each callee an answer names a snapshot of the compile's (nestReg).
	eager := jitRegJobForTest(t, r, drive)
	defer jit.PutWorkspace(eager.w)
	s := eager.snap.s
	live := r.jitRegFeedbackFor(drive, eager.p)
	s.a.Inline, s.a.InlineTargets = jitSnapTable[jitSnapAnsInline]{}, jitSnapTable[jitSnapAnsInlineTargets]{}
	for pc := range eager.p.Code {
		if jitSnapAsks[s.ops[pc]]&(1<<snapInline) != 0 {
			jitRegSnapAskInline(s, live, pc)
			jitRegSnapAskInlineTargets(s, live, pc)
		}
	}
	if len(s.a.Inline.entries())+len(s.a.InlineTargets.entries()) == 0 {
		t.Fatal("no inline site answered on the goroutine")
	}
	for _, c := range append([]*jitSnapshot{s}, mapValues(s.callees)...) {
		jitSnapNoFeedbackForTest(t, c.fb.fn.Name, reflect.ValueOf(&c.a).Elem(), map[uintptr]bool{})
	}
}

// jitSnapNoFeedbackForTest fails where v, of a snapshot's answers, holds a
// feedback -- the live state's, which the runtime writes as it runs --
// rather than a snapshot. It goes through the tables' rows and what ssa's
// types hold, not into the heap's objects an answer names.
func jitSnapNoFeedbackForTest(t *testing.T, name string, v reflect.Value, seen map[uintptr]bool) {
	t.Helper()
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return
		}
		e := v.Elem()
		switch e.Type() {
		case reflect.TypeOf((*jitRegFeedback)(nil)), reflect.TypeOf((*jitFeedback)(nil)):
			t.Errorf("%s: an answer holds a feedback, %v", name, e.Type())
		case reflect.TypeOf((*jitLateCallee)(nil)):
			if _, live := (*jitLateCallee)(e.UnsafePointer()).src.(jitInlineLive); live {
				t.Errorf("%s: an answer leaves a live callee's feedback to the build", name)
			}
		case reflect.TypeOf((*jitRegSnapshot)(nil)):
		default:
			jitSnapNoFeedbackForTest(t, name, e, seen)
		}
	case reflect.Pointer:
		if el := v.Type().Elem(); v.IsNil() || seen[v.Pointer()] || el.PkgPath() != ssaPkgPath && !strings.HasPrefix(el.Name(), "jitSnapRows[") {
			return
		}
		seen[v.Pointer()] = true
		jitSnapNoFeedbackForTest(t, name, v.Elem(), seen)
	case reflect.Struct:
		for i := range v.NumField() {
			jitSnapNoFeedbackForTest(t, name, v.Field(i), seen)
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			jitSnapNoFeedbackForTest(t, name, v.Index(i), seen)
		}
	}
}

var ssaPkgPath = reflect.TypeOf(ssa.InlineSite{}).PkgPath()
