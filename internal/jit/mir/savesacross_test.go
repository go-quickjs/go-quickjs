package mir

import (
	"testing"

	jscompile "github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// TestScanSpillsValueIdleAcrossLoopCalls compiles a loop that calls g
// natively each turn, beside a number read before the loop and after it
// alone (a's), with registers to spare. The number goes to its slot, no
// call saving it: held in a free register, each turn's call had stored
// it and loaded it back. The loop's own values, read each turn more often
// than the call saves them, keep their registers.
func TestScanSpillsValueIdleAcrossLoopCalls(t *testing.T) {
	t.Parallel()
	ast, err := parser.Parse(`function f(g, n, a) { var s = a | 0; for (var i = 0; i < n; i++) s += g(i); return s + a; }`, parser.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fn, err := jscompile.Compile(ast, jscompile.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fn = fn.Constants[0].Fn
	p, err := jitcompile.LowerReg(fn.RegCode(), fn)
	if err != nil {
		t.Fatal(err)
	}
	f, err := ssa.BuildWith(p, nativeCallBenchFeedback{p: p})
	if err != nil {
		t.Fatal(err)
	}
	ssa.Optimize(f)
	enc := abi.Encoding{ValueSize: 16, StoreRef: 1, CallGo: 1}
	c, err := prepare(nil, f, enc, Settings(), amd64Regs)
	if err != nil {
		t.Fatal(err)
	}
	var idle *ssa.Value
	var phis, calls int
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			switch {
			case v.Op == ssa.OpUnboxF64 && v.Args[0].Op == ssa.OpLoadSlot && v.Args[0].Aux == 4:
				idle = v
			case v.Op == ssa.OpPhi && b.LoopHeader:
				phis++
				if l, ok := c.loc(v); !ok || l.reg < 0 {
					t.Errorf("the loop's phi %v has no register (%+v):\n%s", v, l, f)
				}
			case savingCall(v):
				calls++
			}
		}
	}
	// One call: the loop is not peeled, no guard of an invariant on its
	// turn for a peeled iteration to take out.
	if idle == nil || phis != 2 || calls != 1 {
		t.Fatalf("a's number %v, %d loop phis, %d calls; want one, 2, 1:\n%s", idle, phis, calls, f)
	}
	if l, ok := c.loc(idle); !ok || l.reg >= 0 || l.spill < 0 {
		t.Fatalf("a's number %v is at %+v, want its slot alone:\n%s", idle, l, f)
	}
	for _, sv := range c.saves {
		if sv.id == idle.ID {
			t.Fatalf("a call saves a's number %v:\n%s", idle, f)
		}
	}
}

// TestScanKeepsValuesAcrossConditionalCalls compiles a loop that calls g
// natively on four branches of its own, which some turns take and others
// not, beside a number every turn reads (a's): the number keeps its
// register. Counted at the loop's weight, the calls some turns make had
// outweighed the read every turn makes, and the number had gone to its
// slot, loaded at each turn -- as the megamorphic cache's misses, Go's
// reads on branches of their own, had sent mega_late's loop's values to
// their slots.
func TestScanKeepsValuesAcrossConditionalCalls(t *testing.T) {
	t.Parallel()
	ast, err := parser.Parse(`function f(g, n, a) { var s = 0; for (var i = 0; i < n; i++) { if (i & 1) s += g(i); if (i & 2) s += g(i); if (i & 4) s += g(i); if (i & 8) s += g(i); s += a * i } return s }`, parser.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fn, err := jscompile.Compile(ast, jscompile.Options{})
	if err != nil {
		t.Fatal(err)
	}
	fn = fn.Constants[0].Fn
	p, err := jitcompile.LowerReg(fn.RegCode(), fn)
	if err != nil {
		t.Fatal(err)
	}
	f, err := ssa.BuildWith(p, nativeCallBenchFeedback{p: p})
	if err != nil {
		t.Fatal(err)
	}
	ssa.Optimize(f)
	enc := abi.Encoding{ValueSize: 16, StoreRef: 1, CallGo: 1}
	c, err := prepare(nil, f, enc, Settings(), amd64Regs)
	if err != nil {
		t.Fatal(err)
	}
	var read *ssa.Value
	calls := 0
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			switch {
			case v.Op == ssa.OpUnboxF64 && v.Args[0].Op == ssa.OpLoadSlot && v.Args[0].Aux == 4:
				read = v
			case savingCall(v):
				calls++
			}
		}
	}
	if read == nil || calls == 0 {
		t.Fatalf("a's number %v, %d calls; want one and some:\n%s", read, calls, f)
	}
	if l, ok := c.loc(read); !ok || l.reg < 0 {
		t.Fatalf("a's number %v is at %+v, want a register:\n%s", read, l, f)
	}
}
