package mir

import (
	"testing"

	jscompile "github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// TestColorKeepsHolderListedLater colors keep cells where a held cell's
// holder is itself a held cell listed after it (c.heldCells): x2 is read
// from the object x1 is a cell of, and x1 from the object keep cell 0
// holds. A value whose pointer word is x2's keeps cell 0 live while it is,
// so cell 0 and cell 1, written while that value is live, are given cells
// of their own. A single pass over the held cells in their order had found
// x2's set before x1's was made -- empty -- and given both keeps one cell,
// the outer holder's object then free to be collected under the value.
func TestColorKeepsHolderListedLater(t *testing.T) {
	t.Parallel()
	for _, nk := range []int{2, 64, 65} {
		c := keepColorCore(t)
		f := c.f
		f.Keeps = nk
		ids := f.NumValues() - 1
		next := func() int { ids--; return ids }
		val := func(op ssa.Op, args ...*ssa.Value) *ssa.Value {
			return &ssa.Value{ID: next(), Op: op, Args: args}
		}
		a := val(ssa.OpKeep)
		a.Index = 0
		b := val(ssa.OpKeep)
		b.Index = 1
		h1 := val(ssa.OpLoadSlot)
		h1.Shadow = a
		x1 := val(ssa.OpPropCell, val(ssa.OpObjectOf, h1))
		h2 := val(ssa.OpLoadSlot)
		h2.Shadow = x1
		x2 := val(ssa.OpPropCell, val(ssa.OpObjectOf, h2))
		v := val(ssa.OpLoadSlot)
		v.Shadow = x2
		if ids < 0 {
			t.Fatalf("the function has %d values, too few", f.NumValues())
		}
		pos := make([]int, f.NumValues())
		pos[a.ID], pos[b.ID] = 0, 5
		iv := make([]interval, f.NumValues())
		iv[v.ID] = interval{v: v, start: 2, end: 20}
		c.heldCells = []*ssa.Value{x2, x1}
		if err := c.colorKeeps(iv, []*interval{&iv[v.ID]}, pos, []*ssa.Value{a, b}); err != nil {
			t.Fatal(err)
		}
		if f.Keeps != 2 || a.Index == b.Index {
			t.Errorf("keeps %d: %d cells, a in %d and b in %d; want 2 cells, a's and b's apart", nk, f.Keeps, a.Index, b.Index)
		}
	}
}

// TestColorKeepsJoinCheckReadsState colors keep cells past a call that a
// join check follows: x, a value of the call's state whose pointer word is
// in keep cell a, is read by the code no more after the call, but a check
// that fails leaves at the call's state (abi.ExitJoinLeft), whose
// description Go expands at the check and reads x's words from a's cell
// (callWord's ExitKeepWord, callShadow's ExitKeepAddr). So b, a keep
// written between the call and the check, is given a cell of its own; in
// one, it had overwritten x's words before the check read them.
func TestColorKeepsJoinCheckReadsState(t *testing.T) {
	t.Parallel()
	for _, nk := range []int{2, 64, 65} {
		c := keepColorCore(t)
		f := c.f
		f.Keeps = nk
		var st *ssa.FrameState
		var x *ssa.Value
		for _, blk := range f.Blocks {
			for _, v := range blk.Values {
				if v.State == nil || st != nil {
					continue
				}
				for _, s := range v.State.All() {
					if s != nil {
						st, x = v.State, s
						break
					}
				}
			}
		}
		if st == nil {
			t.Fatal("no state names a value")
		}
		ids := f.NumValues() - 1
		next := func() int { ids--; return ids }
		val := func(op ssa.Op, args ...*ssa.Value) *ssa.Value {
			return &ssa.Value{ID: next(), Op: op, Args: args}
		}
		a := val(ssa.OpKeep)
		a.Index = 0
		b := val(ssa.OpKeep)
		b.Index = 1
		call := val(ssa.OpCall)
		call.Index, call.State = -1, st
		check := val(ssa.OpJoinCheck, call)
		if ids < 0 || x.ID >= ids {
			t.Fatalf("the function has %d values, too few", f.NumValues())
		}
		shadow := x.Shadow
		x.Shadow = a
		pos := make([]int, f.NumValues())
		pos[a.ID], pos[call.ID], pos[b.ID], pos[check.ID] = 0, 10, 12, 14
		iv := make([]interval, f.NumValues())
		// x's interval ends at the call, the last of the code's uses.
		iv[x.ID] = interval{v: x, start: 2, end: 10}
		err := c.colorKeeps(iv, []*interval{&iv[x.ID]}, pos, []*ssa.Value{a, call, b, check})
		x.Shadow = shadow
		if err != nil {
			t.Fatal(err)
		}
		if f.Keeps != 2 || a.Index == b.Index {
			t.Errorf("keeps %d: %d cells, a in %d and b in %d; want 2 cells, a's and b's apart", nk, f.Keeps, a.Index, b.Index)
		}
	}
}

// TestColorKeepsUnwrittenKeepHasNoCell colors the keep cells of a function
// one of whose keeps no value writes or reads -- a call built, then dropped
// with its block -- where a loop's polls have a rehome plan: the keep is
// given no cell, and the plan empties none. Taken for cell 0, it had been
// listed as a dead keep's, and with no cell given, cell 0 was the level's
// header's first word, which each rehome then emptied: a construction's
// unfed deoptimization after an on-stack replacement's loop had native
// code read its captured bindings' array as nil.
func TestColorKeepsUnwrittenKeepHasNoCell(t *testing.T) {
	t.Parallel()
	c := keepColorCore(t)
	f := c.f
	f.Keeps = 1
	plan := &rehomePlan{}
	c.rehomes = []*rehomePlan{plan}
	if err := c.colorKeeps(nil, nil, make([]int, f.NumValues()), nil); err != nil {
		t.Fatal(err)
	}
	if f.Keeps != 0 || len(plan.dead) != 0 {
		t.Errorf("%d cells given, a rehome's dead keeps %v; want none of either", f.Keeps, plan.dead)
	}
}

// keepColorCore is a core prepared for a small function, whose values
// number past what TestColorKeepsHolderListedLater's hand-made values need.
func keepColorCore(t *testing.T) *core {
	t.Helper()
	src := "function f(a, b) { var s = 0; for (var i = 0; i < a; i++) s = (s + i * b + (i ^ a) + (i & b)) | 0; return s }"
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
	enc := abi.Encoding{ValueSize: 16, StoreRef: 1, CallGo: 1}
	c, err := prepare(nil, f, enc, Settings(), amd64Regs)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
