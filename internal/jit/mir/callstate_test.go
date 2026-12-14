package mir

import (
	"testing"

	jscompile "github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// TestCallStateMetadata verifies that callState, exitSource, and goArgOf
// describe stable frame slots, keep cells, and stable shadow phis via
// metadata (ExitSlotWord, ExitKeepAddr, ExitKeepWord, CallRecord.Shadow,
// GoRefKeep) rather than forcing hot-path stores or register allocations
// for OpCallCell / OpKeep.
func TestCallStateMetadata(t *testing.T) {
	t.Parallel()
	// A function's whose register 2, a, an instruction writes, and whose
	// register 1, its this, none does (ssa.Func's Written).
	f := callStateFunc(t, "function f(a, b) { a = a + 1; return a + b }")
	f.FrameLocals, f.ThisSlot, f.Locals, f.StackSize, f.Keeps = 6, -1, 6, 4, 3
	var all []*ssa.Value
	val := func(op ssa.Op, typ ssa.Type, aux int, args ...*ssa.Value) *ssa.Value {
		v := &ssa.Value{ID: len(all), Op: op, Type: typ, Aux: aux, Args: args, Index: -1}
		all = append(all, v)
		return v
	}

	// Stable slot load (slot 1), and one of a slot an instruction writes.
	ld := val(ssa.OpLoadSlot, ssa.Tagged, 1)
	written := val(ssa.OpLoadSlot, ssa.Tagged, 2)
	// Earlier call writing keep cell 0 and its OpCallCell / OpKept.
	c1 := val(ssa.OpCall, ssa.Tagged, 0)
	c1.Index = 0
	c1.IC = &ssa.InlineCache{Calls: []*ssa.CallSite{{}}}
	cc1 := val(ssa.OpCallCell, ssa.Source, 0, c1)
	k1 := val(ssa.OpKept, ssa.Tagged, 0, cc1, c1)
	k1.Shadow = cc1
	// Keep writing keep cell 1 and its OpKept.
	kp := val(ssa.OpKeep, ssa.Source, 0, ld)
	kp.Index = 1
	k2 := val(ssa.OpKept, ssa.Tagged, 0, kp, ld)
	k2.Shadow = kp
	// Current native call writing keep cell 2.
	c2 := val(ssa.OpCall, ssa.Tagged, 0)
	c2.Index = 2
	c2.IC = &ssa.InlineCache{Calls: []*ssa.CallSite{{}}}

	c := &core{
		f:      f,
		hasLoc: make([]bool, len(all)),
		locs:   make([]loc, len(all)),
		lazy:   make([]bool, len(all)),
	}

	// exitSource describes both OpKeep and OpCallCell via ExitKeepAddr, a
	// keep cell by its slot in the frame (keepSlot).
	if loc, ok := c.exitSource(kp); !ok || loc != (abi.ExitLoc{Kind: abi.ExitKeepAddr, N: int32(c.keepSlot(1))}) {
		t.Fatalf("exitSource(OpKeep) = %+v, %v; want ExitKeepAddr(1)", loc, ok)
	}
	if loc, ok := c.exitSource(cc1); !ok || loc != (abi.ExitLoc{Kind: abi.ExitKeepAddr, N: int32(c.keepSlot(0))}) {
		t.Fatalf("exitSource(OpCallCell) = %+v, %v; want ExitKeepAddr(0)", loc, ok)
	}

	// callWord describes stable OpLoadSlot via ExitSlotWord and kept values
	// via ExitKeepWord (while refusing the call's own keep cell).
	if loc, ok := c.callWord(ld, nil, c2.Index); !ok || loc != (abi.ExitLoc{Kind: abi.ExitSlotWord, N: 1}) {
		t.Fatalf("callWord(OpLoadSlot) = %+v, %v; want ExitSlotWord(1)", loc, ok)
	}
	if loc, ok := c.callWord(k1, nil, c2.Index); !ok || loc != (abi.ExitLoc{Kind: abi.ExitKeepWord, N: int32(c.keepSlot(0))}) {
		t.Fatalf("callWord(OpKept/OpCallCell) = %+v, %v; want ExitKeepWord(0)", loc, ok)
	}
	if loc, ok := c.callWord(k2, nil, c2.Index); !ok || loc != (abi.ExitLoc{Kind: abi.ExitKeepWord, N: int32(c.keepSlot(1))}) {
		t.Fatalf("callWord(OpKept/OpKeep) = %+v, %v; want ExitKeepWord(1)", loc, ok)
	}
	if loc, ok := c.callWord(written, nil, c2.Index); ok && loc.Kind == abi.ExitSlotWord {
		t.Fatalf("callWord(OpLoadSlot of a written slot) = %+v: the slot may hold another value", loc)
	}
	if loc, ok := c.callWord(k1, nil, 0); ok {
		t.Fatalf("callWord allowed call's own keep cell: %+v", loc)
	}

	// callShadow describes OpCallCell, OpKeep, OpConstSource, and OpPhi of
	// stable shadows without forcing Context.RecordRef writes.
	if sh, ok := c.callShadow(cc1, c2.Index, nil); !ok || sh != (abi.ExitLoc{Kind: abi.ExitKeepAddr, N: int32(c.keepSlot(0))}) {
		t.Fatalf("callShadow(OpCallCell) = %+v, %v; want ExitKeepAddr(0)", sh, ok)
	}
	if sh, ok := c.callShadow(kp, c2.Index, nil); !ok || sh != (abi.ExitLoc{Kind: abi.ExitKeepAddr, N: int32(c.keepSlot(1))}) {
		t.Fatalf("callShadow(OpKeep) = %+v, %v; want ExitKeepAddr(1)", sh, ok)
	}
	if sh, ok := c.callShadow(kp, 1, nil); ok {
		t.Fatalf("callShadow allowed call's own keep cell: %+v", sh)
	}
	csNone := val(ssa.OpConstSource, ssa.Source, -1)
	if sh, ok := c.callShadow(csNone, c2.Index, nil); !ok || sh != (abi.ExitLoc{Kind: abi.ExitConst, N: -1}) {
		t.Fatalf("callShadow(ConstSource(-1)) = %+v, %v; want ExitConst(-1)", sh, ok)
	}
	csSlot := val(ssa.OpConstSource, ssa.Source, 2)
	if sh, ok := c.callShadow(csSlot, c2.Index, nil); !ok || sh != (abi.ExitLoc{Kind: abi.ExitSlotAddr, N: 2}) {
		t.Fatalf("callShadow(ConstSource(2)) = %+v, %v; want ExitSlotAddr(2)", sh, ok)
	}
	shPhi := val(ssa.OpPhi, ssa.Source, 0, csSlot, kp)
	c.hasLoc = append(c.hasLoc, false, false, true)
	c.locs = append(c.locs, loc{}, loc{}, loc{reg: -1, spill: 7})
	c.lazy = append(c.lazy, false, false, false)
	if sh, ok := c.callShadow(shPhi, c2.Index, nil); !ok || sh != (abi.ExitLoc{Kind: abi.ExitSpill, N: 7}) {
		t.Fatalf("callShadow(stable shadow phi) = %+v, %v; want ExitSpill(7)", sh, ok)
	}
	// A shadow phi that can point to a mutable property cell is not stable.
	propCell := val(ssa.OpPropCell, ssa.Source, 0)
	badPhi := val(ssa.OpPhi, ssa.Source, 0, csSlot, propCell)
	c.hasLoc = append(c.hasLoc, false, true)
	c.locs = append(c.locs, loc{}, loc{reg: -1, spill: 8})
	c.lazy = append(c.lazy, false, false)
	if sh, ok := c.callShadow(badPhi, c2.Index, nil); ok {
		t.Fatalf("callShadow accepted mutable OpPropCell phi: %+v", sh)
	}

	// goArgOf maps ExitKeepAddr to GoRefKeep.
	c.hasLoc[k2.ID] = true
	c.locs[k2.ID] = loc{reg: 3, spill: -1}
	// Its number word in register 3, which a call of Go's snapshot holds.
	c.gprs, c.used[0] = []int{3}, 1<<3
	arg, ok := c.goArgOf(k2)
	if !ok || arg.Ref != abi.GoRefKeep || arg.From != int32(c.keepSlot(1)) {
		t.Fatalf("goArgOf(OpKept/OpKeep) = %+v, %v; want GoRefKeep(1)", arg, ok)
	}
}

// A spilled constant cell can supply its address to an exit. A Go call
// that has no argument description for that address writes its argument,
// including its reference, at the call site.
func TestRematerializedCellSource(t *testing.T) {
	t.Parallel()
	cell := &ssa.Value{ID: 0, Op: ssa.OpConstCell, Type: ssa.Source}
	cell.Const.Bits = 0x62000
	x := &ssa.Value{ID: 1, Op: ssa.OpLoadCell, Type: ssa.Tagged, Args: []*ssa.Value{cell}, Shadow: cell}
	c := &core{f: &ssa.Func{FrameLocals: 3}, locs: []loc{{reg: -1, spill: 0}, {reg: -1, spill: 1}},
		hasLoc: []bool{true, true}, lazy: make([]bool, 2)}
	c.homeSpills([]*ssa.Value{cell}, nil, nil)
	source, ok := c.exitSource(cell)
	if !c.isLazy(cell) || !ok || source.Kind != abi.ExitConst || c.exitFrame.Words[source.N] != cell.Const.Bits {
		t.Fatalf("constant cell source = %+v, lazy %t", source, c.isLazy(cell))
	}
	if _, ok := c.goArgOf(x); ok {
		t.Fatal("Go call describes the constant cell as a primitive's absent source")
	}
	cell.Op, cell.Index = ssa.OpLocalCell, 2
	if src, ok := c.exitSource(cell); !ok || src != (abi.ExitLoc{Kind: abi.ExitSlotAddr, N: 2}) {
		t.Fatalf("captured local source = %+v, %t", src, ok)
	}
}

// TestLazyCallCellNotDropped verifies that a call whose OpCallCell is lazy
// (not used by a phi) is not marked resultDropped.
func TestLazyCallCellNotDropped(t *testing.T) {
	t.Parallel()
	ast, err := parser.Parse(`function f(g, n) { let s = 0; for (let i = 0; i < n; i++) { let r = g(i); s += r.x; } return s }`, parser.Options{})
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
		t.Fatalf("prepare: %v", err)
	}
	found := false
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op != ssa.OpCallCell {
				continue
			}
			found = true
			if !c.isLazy(v) {
				t.Fatalf("expected OpCallCell %v to be lazy", v)
			}
			if c.resultDropped(v.Args[0]) {
				t.Fatalf("call %v with live lazy OpCallCell %v was marked resultDropped", v.Args[0], v)
			}
		}
	}
	if !found {
		t.Fatalf("expected at least one OpCallCell in compiled function")
	}
}

// callStateFunc is the SSA of src's first function, built and optimized.
func callStateFunc(t *testing.T, src string) *ssa.Func {
	t.Helper()
	ast, err := parser.Parse(src, parser.Options{})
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
	f, err := ssa.Build(p)
	if err != nil {
		t.Fatal(err)
	}
	ssa.Optimize(f)
	return f
}
