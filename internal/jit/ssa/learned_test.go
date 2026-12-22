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
