package ssa

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

// failedSite is a site whose speculation has failed.
type failedSite struct{ knowsNothing }

func (failedSite) Generic(int) bool { return true }

// A deoptimizing guard at a site built generic is a bug the check names,
// but for those learnedExempt lists for the operation; and a build of the
// key of a computed member, whose guard had been one, has none.
func TestCheckLearned(t *testing.T) {
	t.Parallel()
	check := func(op Op, kind ir.ExitKind, learned bool, at ir.Op) (msg string) {
		f := &Func{}
		b := &Block{Kind: BlockReturn}
		f.Blocks = []*Block{b}
		b.Values = []*Value{{Op: op, Aux: int(kind), Block: b, State: &FrameState{PC: 7, learned: learned, learnedAt: at}}}
		defer func() {
			if v := recover(); v != nil {
				msg = v.(string)
			}
		}()
		checkLearned(f)
		return ""
	}
	if msg := check(OpArrayOf, ir.GuardExit, true, ir.ArrayKey); !strings.Contains(msg, "arrayof") || !strings.Contains(msg, "pc 7") {
		t.Errorf("a deoptimizing guard at a site built generic: %q", msg)
	}
	for _, c := range []struct {
		op      Op
		kind    ir.ExitKind
		learned bool
		at      ir.Op
	}{
		{OpArrayOf, ir.HostExit, true, ir.ArrayKey},
		{OpArrayOf, ir.GuardExit, false, ir.ArrayKey},
		{OpPropCell, ir.GuardExit, true, ir.PropertyRead},
		{OpTruth, ir.GuardExit, true, ir.Branch},
	} {
		if msg := check(c.op, c.kind, c.learned, c.at); msg != "" {
			t.Errorf("%v exiting %d: %s", c.op, c.kind, msg)
		}
	}
	for _, x := range learnedExempt {
		if x.why == "" {
			t.Errorf("%v at %v exempt with no reason", x.ops, x.at)
		}
	}
	p := &ir.Program{Locals: 3, Code: []ir.Instruction{
		{Op: ir.ArrayKey, Left: ir.Slot(0), Right: ir.Slot(1), Dest: 2},
		{Op: ir.Return, Left: ir.Slot(2)},
	}, Maps: []ir.StateMap{{PC: 0}, {PC: 1}}}
	w := &Workspace{CheckLearned: true}
	f, err := BuildInAt(w, p, failedSite{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	Optimize(f)
}

// globalSite is a read of a global whose speculation has failed, or not:
// fixed, its value undefined and its place in the global object checked, or
// a binding that may change.
type globalSite struct {
	knowsNothing
	fixed, failed bool
}

func (s globalSite) Generic(int) bool { return s.failed }

func (s globalSite) Global(int) (GlobalSite, bool) {
	return GlobalSite{Key: 7, Index: 2, Fixed: s.fixed, Constant: ir.Value{Kind: ir.Undefined}}, true
}

// The check of a fixed global's place stays a deoptimization once its site
// has failed, marked as the one checkLearned lets stand (fixedRefails); a
// site that may change leaves to Go once it has failed; and the check
// unmarked, or the mark on another guard, is the panic it was.
func TestFixedGlobalLearned(t *testing.T) {
	t.Parallel()
	build := func(fb globalSite) (*Func, *Value) {
		t.Helper()
		p := &ir.Program{Locals: 1, Code: []ir.Instruction{
			{Op: ir.BindingRead, Dest: 0},
			{Op: ir.Return, Left: ir.Slot(0)},
		}, Maps: []ir.StateMap{{PC: 0}, {PC: 1}}}
		f, err := BuildInAt(&Workspace{CheckLearned: true}, p, fb, 0)
		if err != nil {
			t.Fatal(err)
		}
		var cell *Value
		for _, b := range f.Blocks {
			for _, v := range b.Values {
				if v.Op == OpGlobalCell {
					if cell != nil {
						t.Fatalf("%+v: two checks of the global's place", fb)
					}
					cell = v
				}
			}
		}
		if cell == nil {
			t.Fatalf("%+v: no check of the global's place", fb)
		}
		return f, cell
	}
	panics := func(f *Func) (msg string) {
		defer func() {
			if v := recover(); v != nil {
				msg = v.(string)
			}
		}()
		checkLearned(f)
		return ""
	}
	for _, c := range []struct {
		fb     globalSite
		exit   ir.ExitKind
		marked bool
	}{
		{globalSite{fixed: true}, ir.GuardExit, false},
		{globalSite{fixed: true, failed: true}, ir.GuardExit, true},
		{globalSite{}, ir.GuardExit, false},
		{globalSite{failed: true}, ir.HostExit, false},
	} {
		f, cell := build(c.fb)
		if got := ir.ExitKind(cell.Aux); got != c.exit || cell.FixedChecked != c.marked {
			t.Errorf("%+v: the check exits %v, marked %v; want %v, %v", c.fb, got, cell.FixedChecked, c.exit, c.marked)
		}
		if msg := panics(f); msg != "" {
			t.Errorf("%+v: %s", c.fb, msg)
		}
		Optimize(f)
	}
	f, cell := build(globalSite{fixed: true, failed: true})
	cell.FixedChecked = false
	if msg := panics(f); !strings.Contains(msg, "globalcell") {
		t.Errorf("the fixed check unmarked at a site built generic: %q, want the panic", msg)
	}
	f, cell = build(globalSite{fixed: true, failed: true})
	cell.Op = OpLexCell
	if msg := panics(f); !strings.Contains(msg, "lexcell") {
		t.Errorf("the mark on another guard at a site built generic: %q, want the panic", msg)
	}
}
