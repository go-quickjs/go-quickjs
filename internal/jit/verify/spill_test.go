//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package verify

import (
	"fmt"
	"math/bits"
	"slices"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/arch/x86/x86asm"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// loopBlocks is the blocks of f's loops: each header's, and those that
// reach one of its back edges without passing it.
func loopBlocks(f *ssa.Func) map[*ssa.Block]bool {
	in := map[*ssa.Block]bool{}
	for _, h := range f.Blocks {
		if !h.LoopHeader {
			continue
		}
		in[h] = true
		var stack []*ssa.Block
		for i, p := range h.Preds {
			if h.Backedge[i] && !in[p] {
				in[p] = true
				stack = append(stack, p)
			}
		}
		for len(stack) > 0 {
			b := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			for _, p := range b.Preds {
				if !in[p] {
					in[p] = true
					stack = append(stack, p)
				}
			}
		}
	}
	return in
}

// floatSlotAccess reports an instruction that reads or writes a spill slot
// from or to a floating-point register (spillAccess's general ones).
func floatSlotAccess(mc *mir.Code, in x86asm.Inst) bool {
	if in.Op != x86asm.MOVSD_XMM {
		return false
	}
	for _, a := range in.Args[:2] {
		if m, ok := a.(x86asm.Mem); ok && m.Base == x86asm.RDX && m.Disp >= int64(mc.SpillBase())*16 && m.Disp < int64(mc.SpillBase()+mc.Spills)*16 && m.Disp%16 == 0 {
			return true
		}
	}
	return false
}

// The allocation spills, of the intervals that vie for a register, the one
// whose slot costs least for what it gives up (mir's allocate): here the
// parameters, read once after the loop, not the loop's sums and counter,
// read and written every turn -- each read from its own slot where it is
// used, stored nowhere (homeSpills). Compiled with no feedback, as each lowering
// makes it, the function's numbers are floats, and the parameters go round
// the loop as phis of their own, beside the sums, in fourteen registers.
// Spilling whichever ended last, the allocation had put three of the sums
// in slots, stored and loaded back each turn, as they live to the return,
// past the parameters' phis.
func TestMirSpillsWhatTheLoopDoesNotRead(t *testing.T) {
	enc := abi.Encoding{ValueSize: 16, NumOffset: 0, RefOffset: 8,
		Undefined: 0xFFF8000000000001, Null: 0xFFF8000000000002, True: 0xFFF8000000000103,
		False: 0xFFF8000000000003, Uninitialized: 0xFFF8000000000008, CanonicalNaN: 0x7FF8000000000000,
		Object: 0xFFF8000000000007, Mega: true, UndefinedCell: 0x60000, StoreRef: 0x70000, WriteBarrier: 0x71000}
	// Ten parameters: register code's carry all four sums as int32s (ssa's
	// intPhis), so that with eight the parameters' phis and the counter fit
	// the floating-point registers and nothing was spilled.
	for _, src := range []string{
		`function f(a,b,c,d,e,g,h,k,l,m,n){let s0=0,s1=0,s2=0,s3=0;for(let i=0;i<n;i++){s0=(s0+i)|0;s1=(s1+s0)|0;s2=(s2^s1)|0;s3=(s3+s2)|0}const t=(a|0)+(b|0)+(c|0)+(d|0)+(e|0)+(g|0)+(h|0)+(k|0)+(l|0)+(m|0);return(t+s0+s1+s2+s3)|0}`,
		`function f(a,b,c,d,e,g,h,k,l,m,n){let s0=0,s1=0,s2=0,s3=0;for(let i=0;i<n;i++){s0=(s0+i)|0;s1=(s1+s0)|0;s2=(s2^s1)|0;s3=(s3+s2)|0}return(a+b+c+d+e+g+h+k+l+m+s0+s1+s2+s3)|0}`,
	} {
		ps := lowered(t, src)
		if len(ps) == 0 {
			t.Fatalf("%s: not lowered", src)
		}
		for i, p := range ps {
			f, err := ssa.BuildWith(p, globals{})
			if err != nil {
				t.Fatalf("%s (%d): %v", src, i, err)
			}
			regShape(f, p)
			ssa.Optimize(f)
			mc, err := mir.CompileAMD64With(f, enc, annotated())
			if err != nil {
				t.Fatalf("%s (%d): %v", src, i, err)
			}
			loop := loopBlocks(f)
			if len(loop) == 0 {
				t.Fatalf("%s (%d): no loop:\n%s", src, i, f)
			}
			locs := " " + mc.Locations()
			spilled := strings.Count(locs, "spill")
			// A parameter spilled is read from its own slot again where it
			// is used (mir's homeSpills): an entry's load with no location,
			// which an operand reads.
			read := map[*ssa.Value]bool{}
			for _, b := range f.Blocks {
				for _, v := range b.Values {
					for _, a := range v.Args {
						read[a] = true
					}
				}
			}
			for _, b := range f.Blocks {
				for _, v := range b.Values {
					if v.Op == ssa.OpLoadSlot && v.Aux >= 2 && v.Aux < f.Params && read[v] && strings.Contains(locs, fmt.Sprintf(" %v:lazy", v)) {
						spilled++
					}
				}
			}
			if spilled == 0 {
				t.Fatalf("%s (%d): nothing spilled, the test asks for too few registers: %s", src, i, locs)
			}
			// No value of the loop's in a slot but a phi the loop does not
			// change, its own argument at the back edge, which the loop's
			// code neither reads nor writes.
			for b := range loop {
				for _, v := range b.Values {
					if v.Op == ssa.OpPhi && slices.Contains(v.Args, v) {
						continue
					}
					if strings.Contains(locs, fmt.Sprintf(" %v:spill", v)) {
						t.Errorf("%s (%d): %v of the loop's b%d spilled:\n%s\n%s", src, i, v, b.ID, f, locs)
					}
				}
			}
			// Nor any slot read or written in the loop's code: its values'
			// stretches and its edges'.
			for k, m := range mc.Marks {
				var id int
				in := false
				if _, err := fmt.Sscanf(m.Tag, "v%d ", &id); err == nil {
					for b := range loop {
						for _, v := range b.Values {
							in = in || v.ID == id
						}
					}
				} else if strings.HasPrefix(m.Tag, "edge ") {
					var from, to int
					if _, err := fmt.Sscanf(m.Tag, "edge b%d->b%d", &from, &to); err == nil {
						for b := range loop {
							in = in || b.ID == to && b.LoopHeader && func() bool {
								for _, p := range b.Preds {
									if p.ID == from && loop[p] {
										return true
									}
								}
								return false
							}()
						}
					}
				}
				if !in {
					continue
				}
				for _, ins := range stretch(mc, k) {
					if spillAccess(mc, ins) || floatSlotAccess(mc, ins) {
						t.Errorf("%s (%d): %s reads or writes a spill slot: %v", src, i, m.Tag, ins)
					}
				}
			}
		}
	}
}

// slotCorpus is loops of k values each turn changes, k from 6 to 20, each
// alone and inside another loop: more values than registers, so that
// which are spilled decides how many slots the code reads and writes.
func slotCorpus() []string {
	var out []string
	for k := 6; k <= 20; k += 2 {
		for form := range 4 {
			var vs, us, rs []string
			for j := range k {
				vs = append(vs, fmt.Sprintf("a%d=o.p%d", j, j%4))
				us = append(us, []string{
					fmt.Sprintf("a%d=(a%d+a%d)|0", j, j, (j+1)%k),
					fmt.Sprintf("a%d=a%d*0.5+a%d", j, j, (j+1)%k),
					fmt.Sprintf("if(a%d>i)a%d=(a%d-i)|0", j, j, j),
					fmt.Sprintf("a%d=o.p%d+a%d", j, j%4, (j+3)%k),
				}[form])
				rs = append(rs, fmt.Sprintf("a%d", j))
			}
			let, body, ret := "let "+strings.Join(vs, ",")+";", strings.Join(us, ";"), "return "+strings.Join(rs, "+")
			out = append(out,
				"function f(o,n){"+let+"for(let i=0;i<n;i++){"+body+"}"+ret+"}",
				"function f(o,n){"+let+"for(let j=0;j<n;j++){for(let i=0;i<n;i++){"+body+"}o.q=a1}"+ret+"}")
		}
	}
	return out
}

// loopMasks is, by block ID, the loops holding each block of f, a bit
// each: a loop's header and the blocks that reach one of its back edges
// without passing it.
func loopMasks(f *ssa.Func) map[int]uint64 {
	in := map[int]uint64{}
	bit := 0
	for _, h := range f.Blocks {
		if !h.LoopHeader || bit == 64 {
			continue
		}
		m := uint64(1) << bit
		bit++
		in[h.ID] |= m
		for i, p := range h.Preds {
			if !h.Backedge[i] {
				continue
			}
			stack := []*ssa.Block{p}
			for len(stack) > 0 {
				b := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				if in[b.ID]&m != 0 {
					continue
				}
				in[b.ID] |= m
				stack = append(stack, b.Preds...)
			}
		}
	}
	return in
}

// loopWeight is slotTraffic's weight of a block in loops mask: 16 to the
// power of the loops holding it, at most three.
func loopWeight(mask uint64) int { return []int{1, 16, 256, 4096}[min(bits.OnesCount64(mask), 3)] }

// propertyLoads is how often code of f loads a property's value or a
// cell's as it runs, each weighed as slotTraffic weighs a slot's access:
// the memory a property's read reads, OpPropRead's and OpLoadCell's.
func propertyLoads(f *ssa.Func) int {
	in, n := loopMasks(f), 0
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op == ssa.OpPropRead || v.Op == ssa.OpLoadCell {
				n += loopWeight(in[b.ID])
			}
		}
	}
	return n
}

// slotTraffic is how often code mc of f reads or writes a spill slot as it
// runs, in all and in its edges' moves: each access weighed as the
// allocator weighs its block (mir's edgeWeights), 16 to the power of the
// loops holding it, at most three -- an edge's, the loops holding both its
// ends -- and an exit's or a cold path's as the function's entry.
func slotTraffic(f *ssa.Func, mc *mir.Code) (all, edges int) {
	in := loopMasks(f)
	block := map[string]int{}
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			block[fmt.Sprintf("v%d", v.ID)] = b.ID
		}
	}
	weight := loopWeight
	id := func(s string) int { n, _ := strconv.Atoi(strings.TrimPrefix(s, "b")); return n }
	for k, m := range mc.Marks {
		w, edge := 1, false
		switch fs := strings.Fields(m.Tag); {
		case len(fs) == 0:
		case fs[0] == "edge":
			ends := strings.Split(fs[1], "->")
			w, edge = weight(in[id(ends[0])]&in[id(ends[1])]), true
		case strings.HasPrefix(fs[0], "v"):
			if b, ok := block[fs[0]]; ok {
				w = weight(in[b])
			}
		case strings.HasPrefix(fs[0], "b"):
			w = weight(in[id(fs[0])])
		}
		for _, in := range stretch(mc, k) {
			if spillAccess(mc, in) || floatSlotAccess(mc, in) {
				all += w
				if edge {
					edges += w
				}
			}
		}
	}
	return all, edges
}

// How often the code reads or writes a spill slot as it runs (slotTraffic),
// in all and in the edges' moves, over slotCorpus as each lowering makes
// it: what the spill choice (mir's allocate) decides. Spilling whichever
// interval ended last, at 04862771: 1159078, 518316 of it in edges. By the
// cost of each in a slot, for what it frees: 917902 and 553508. Counting a
// phi's move as none where the phi or its argument is in a slot the other
// may share (allocate's inSlot): 906324 and 542374. Splitting rather than
// spilling a value whose uses but frame states' are behind: 906328 and
// 542378, a store more at four functions' entries. At 8be778b6, 201150
// and 53986; with the spill classes (mir's spillClasses), 199934 and
// 52770: 165784 of it in the first three forms, 34150 in the fourth,
// a(j)=o.p(j%4)+a(k), which loaded o's properties 56992 times more
// (propertyLoads), 58240 in all.
//
// Load elimination (ssa's facts' walk) reads each of o's four properties
// once, before the loops, which do not write them, and carries the values
// through: the fourth form's loads become values live through its loops,
// spilled and reloaded where its registers run out, as TurboFan's
// LoadElimination replaces a field's load the loop does not kill with the
// value before the loop (load-elimination.cc, ComputeLoopState kills only
// the fields the loop writes) and its allocator spills what that leaves
// live. So the traffic held is the memory the code reads and writes as it
// runs: the spill slots' and the property loads' (propertyLoads), at most
// 258174, the record's 199934 and its loads' 58240; the first three forms,
// which load o's properties only before their loops, are held to their
// slots' 165784 alone; and the edges to 52770, as before.
func TestMirSlotsOfLoops(t *testing.T) {
	enc := abi.Encoding{ValueSize: 16, NumOffset: 0, RefOffset: 8,
		Undefined: 0xFFF8000000000001, Null: 0xFFF8000000000002, True: 0xFFF8000000000103,
		False: 0xFFF8000000000003, Uninitialized: 0xFFF8000000000008, CanonicalNaN: 0x7FF8000000000000,
		Object: 0xFFF8000000000007, Mega: true, UndefinedCell: 0x60000, StoreRef: 0x70000, WriteBarrier: 0x71000}
	edges, all, loads, first := 0, 0, 0, 0
	for k, src := range slotCorpus() {
		for i, p := range lowered(t, src) {
			f, err := ssa.BuildWith(p, stepping{props{p: p}})
			if err != nil {
				t.Fatalf("%s (%d): %v", src, i, err)
			}
			regShape(f, p)
			ssa.Optimize(f)
			mc, err := mir.CompileAMD64With(f, enc, annotated())
			if err != nil {
				t.Fatalf("%s (%d): %v", src, i, err)
			}
			a, e := slotTraffic(f, mc)
			all, edges, loads = all+a, edges+e, loads+propertyLoads(f)
			if form := k / 2 % 4; form < 3 {
				first += a
			}
		}
	}
	t.Logf("slot traffic %d, %d of it in edges, %d in the first three forms; property loads %d", all, edges, first, loads)
	if all+loads > 258174 || first > 165784 || edges > 52770 {
		t.Errorf("slot traffic %d and property loads %d, %d of the traffic in edges, %d in the first three forms: want at most 258174 in all, 52770 and 165784", all, loads, edges, first)
	}
}

// spillClassCorpus is functions of k values live through m loops one
// after another inside another, each run or else passed by on a path laid
// out after it, each changing two of them: more values than registers,
// each loop's header entered by on-stack replacement too, so that every
// value has a phi at every header, and the values of one variable meet in
// their intervals -- one live in the loop, another on the path past it,
// laid out after the loop -- as in Octane zlib's largest asm.js function.
func spillClassCorpus() []string {
	var out []string
	for _, k := range []int{24, 40} {
		for _, m := range []int{4, 8} {
			var vs, rs, body []string
			for j := range k {
				vs = append(vs, fmt.Sprintf("v%d=o.p%d|0", j, j%4))
				rs = append(rs, fmt.Sprintf("v%d", j))
			}
			for l := range m {
				a, b := (2*l)%k, (2*l+1)%k
				body = append(body, fmt.Sprintf("if((j>>%d)&1){for(let i=0;i<n;i++){v%d=(v%d+i)|0;if(i&1)v%d=(v%d^v%d)|0}}else{v%d=(v%d^j)|0}", l, a, a, b, b, a, b, b))
			}
			out = append(out, "function f(o,n){let "+strings.Join(vs, ",")+";for(let j=0;j<n;j++){"+strings.Join(body, "")+"}return "+strings.Join(rs, "+")+"}")
		}
	}
	return out
}

// The values of a phi's spill class share its slot (mir's spillClasses):
// where their intervals meet but they are never live at once, an edge
// between two of them moves nothing. Given only the groups, whose members'
// intervals meet none of each other's, spillClassCorpus's code read and
// wrote slots 141,610 times, 121,476 of them at its edges, at 8be778b6;
// with the classes, 56,838 and 36,296.
func TestMirSpillClassesOfLoops(t *testing.T) {
	enc := abi.Encoding{ValueSize: 16, NumOffset: 0, RefOffset: 8,
		Undefined: 0xFFF8000000000001, Null: 0xFFF8000000000002, True: 0xFFF8000000000103,
		False: 0xFFF8000000000003, Uninitialized: 0xFFF8000000000008, CanonicalNaN: 0x7FF8000000000000,
		Object: 0xFFF8000000000007, Mega: true, UndefinedCell: 0x60000, StoreRef: 0x70000, WriteBarrier: 0x71000}
	edges, all := 0, 0
	for _, src := range spillClassCorpus() {
		for i, p := range lowered(t, src) {
			f, err := ssa.BuildWith(p, stepping{props{p: p}})
			if err != nil {
				t.Fatalf("%s (%d): %v", src, i, err)
			}
			regShape(f, p)
			ssa.Optimize(f)
			mc, err := mir.CompileAMD64With(f, enc, annotated())
			if err != nil {
				t.Fatalf("%s (%d): %v", src, i, err)
			}
			a, e := slotTraffic(f, mc)
			all, edges = all+a, edges+e
		}
	}
	t.Logf("slot traffic %d, %d of it in edges", all, edges)
	if all > 56838 || edges > 36296 {
		t.Errorf("slot traffic %d, %d of it in edges: want at most 56838 and 36296", all, edges)
	}
}

// reloads lists where code mc of f loads a spill slot that its block
// wrote before it, in its own code: a value stored as it is made and
// loaded back for a use further on, in one block's turn.
func reloads(f *ssa.Func, mc *mir.Code, blocks map[*ssa.Block]bool) []string {
	block := map[int]*ssa.Block{}
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			block[v.ID] = b
		}
	}
	var out []string
	var cur *ssa.Block
	stored := map[int64]string{}
	for k, m := range mc.Marks {
		var id int
		if _, err := fmt.Sscanf(m.Tag, "v%d ", &id); err != nil || block[id] == nil || !blocks[block[id]] {
			// Not a value's of the blocks: an edge, a cold path, an exit.
			cur = nil
			continue
		}
		if b := block[id]; b != cur {
			cur = b
			clear(stored)
		}
		for _, in := range stretch(mc, k) {
			if !spillAccess(mc, in) && !floatSlotAccess(mc, in) {
				continue
			}
			if mem, ok := in.Args[0].(x86asm.Mem); ok {
				stored[mem.Disp] = m.Tag
			} else if mem, ok := in.Args[1].(x86asm.Mem); ok {
				if at, ok := stored[mem.Disp]; ok {
					out = append(out, fmt.Sprintf("b%d: slot %#x stored at %s, loaded at %s", cur.ID, mem.Disp, at, m.Tag))
				}
			}
		}
	}
	return out
}

// A value whose uses but frame states' are all behind, when a register is
// wanted, is split rather than spilled (mir's allocate): it keeps its
// register up to its last such use, and its slot, written as it is made,
// is what the frame states after read. Here a loop of BigInt.asUintN's
// and asIntN's, as microbench's bigint64_fnv1a has them, every register
// taken: each reads the global BigInt -- its cell, then the function --
// whose next instruction reads asUintN off it, and which only the frame
// states read after, to the call, which reads no receiver. Spilling
// whole, the allocation kept those in their registers and spilled a value
// the turn read again (a shift's result, read by the zero-extension three
// instructions on): stored and loaded back each turn. Split, the cells
// and the function are stored as they are made and nothing the turn
// stores is loaded back in it.
//
// The global's reads are found again (ssa's facts' walk): a loop that
// writes no binding reads BigInt's cell and function once, before it, and
// carries them through, as TurboFan's code reads a global's constant cell
// at its compile, so bigCorpus's loop reads neither again. Its turn here
// ends with a write of a global binding, which kills what the loop knew of
// the global object's properties: the function is read each turn again.
// Some value of the loop's own blocks is split.
func TestMirSplitsWhatOnlyStatesRead(t *testing.T) {
	enc := abi.Encoding{ValueSize: 16, NumOffset: 0, RefOffset: 8,
		Undefined: 0xFFF8000000000001, Null: 0xFFF8000000000002, True: 0xFFF8000000000103,
		False: 0xFFF8000000000003, Uninitialized: 0xFFF8000000000008, CanonicalNaN: 0x7FF8000000000000,
		Object: 0xFFF8000000000007, Mega: true, UndefinedCell: 0x60000, StoreRef: 0x70000, WriteBarrier: 0x71000}
	src := `function f(n,x){for(let i=0;i<n;i++){x^=BigInt.asUintN(64,x<<13n);x^=x>>7n;x^=BigInt.asIntN(64,x<<17n);g=x}return x}`
	for i, p := range lowered(t, src) {
		f, err := ssa.BuildWith(p, bigs{p: p})
		if err != nil {
			t.Fatalf("%s (%d): %v", src, i, err)
		}
		regShape(f, p)
		ssa.Optimize(f)
		mc, err := mir.CompileAMD64With(f, enc, annotated())
		if err != nil {
			t.Fatalf("%s (%d): %v", src, i, err)
		}
		locs := mc.Locations()
		at := map[string]string{}
		for _, l := range strings.Fields(locs) {
			if v, loc, ok := strings.Cut(l, ":"); ok {
				at[v] = loc
			}
		}
		split := false
		for b := range loopBlocks(f) {
			for _, v := range b.Values {
				split = split || strings.Contains(at[v.String()], "+spill")
			}
		}
		if !split {
			t.Errorf("%s (%d): nothing in the loop split: %s", src, i, locs)
		}
		for _, r := range reloads(f, mc, loopBlocks(f)) {
			t.Errorf("%s (%d): %s\n%s\n%s", src, i, r, f, locs)
		}
	}
}

// An entry's load of a slot that only its unboxing there reads, and frame
// states, holds no register (mir's findLazy): the unboxing reads the slot
// itself. An entry of a loop of many locals had held each loaded number
// in a register to its last guard, as many as it loads -- the four sums'
// loop, entered at its header, eleven, which spilled four. The header's
// entry is the code compiled for the loop apart (osrBuilds).
func TestMirEntryLoadsUnboxed(t *testing.T) {
	enc := abi.Encoding{ValueSize: 16, NumOffset: 0, RefOffset: 8,
		Undefined: 0xFFF8000000000001, Null: 0xFFF8000000000002, True: 0xFFF8000000000103,
		False: 0xFFF8000000000003, Uninitialized: 0xFFF8000000000008, CanonicalNaN: 0x7FF8000000000000,
		Object: 0xFFF8000000000007, Mega: true, UndefinedCell: 0x60000, StoreRef: 0x70000, WriteBarrier: 0x71000}
	src := `function f(a,b,c,d,n){let s0=0,s1=0,s2=0,s3=0;for(let i=0;i<n;i++){s0=(s0+i)|0;s1=(s1+s0)|0;s2=(s2^s1)|0;s3=(s3+s2)|0}return(a+b+c+d+s0+s1+s2+s3)|0}`
	checked := 0
	for i, p := range lowered(t, src) {
		f, err := ssa.BuildWith(p, globals{})
		if err != nil {
			t.Fatalf("%s (%d): %v", src, i, err)
		}
		// The function's own code, entered at its start alone, and the
		// code for its loop, compiled apart and entered at the header,
		// which loads every live register there (osrBuilds).
		osr, err := osrBuilds(p, globals{})
		if err != nil {
			t.Fatalf("%s (%d): %v", src, i, err)
		}
		for _, f := range append([]*ssa.Func{f}, osr...) {
			regShape(f, p)
			ssa.Optimize(f)
			mc, err := mir.CompileAMD64(f, enc)
			if err != nil {
				t.Fatalf("%s (%d): %v", src, i, err)
			}
			locs := " " + mc.Locations()
			for _, b := range f.Blocks {
				if b.PC >= 0 {
					continue
				}
				for _, v := range b.Values {
					if v.Op != ssa.OpLoadSlot || !onlyUnboxedIn(f, v, b) {
						continue
					}
					checked++
					if !strings.Contains(locs, fmt.Sprintf(" %v:lazy", v)) {
						t.Errorf("%s (%d): %v, which only its unboxing reads, has a location:\n%s\n%s", src, i, v, f, locs)
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Fatalf("%s: no entry's load only its unboxing reads", src)
	}
}

// A parameter only a loop's test unboxes, n of i<n, holds no register or
// slot of its own through the loop (mir's findLazy): the function's own
// code, entered at its start alone, unboxes it first in the block after
// its entry block, where the loop's test is copied before the loop, and
// the code for the loop, compiled apart, in its peeled turn after the
// header's entry; nothing between writes the frame, and the unboxing reads
// the slot. A generator's code, entered again after each yield, has an
// entry block of its own at each resumption, whose loads the same rule
// covers from that entry. On both targets; held in a register or a spill
// slot, n had cost the loop of f(o,n) a slot (TestMirPhisCoalesced's
// spills 18 where they had been 12).
func TestMirStartLoadsUnboxed(t *testing.T) {
	enc := abi.Encoding{ValueSize: 16, NumOffset: 0, RefOffset: 8,
		Undefined: 0xFFF8000000000001, Null: 0xFFF8000000000002, True: 0xFFF8000000000103,
		False: 0xFFF8000000000003, Uninitialized: 0xFFF8000000000008, CanonicalNaN: 0x7FF8000000000000,
		Object: 0xFFF8000000000007, Mega: true, UndefinedCell: 0x60000, StoreRef: 0x70000, WriteBarrier: 0x71000}
	checked := map[string]int{}
	check := func(name, kind string, f *ssa.Func, p *ir.Program) {
		regShape(f, p)
		ssa.Optimize(f)
		var loads []*ssa.Value
		for _, b := range f.Blocks {
			if len(b.Preds) != 0 {
				continue
			}
			for _, v := range b.Values {
				if v.Op == ssa.OpLoadSlot && onlyUnboxedIn(f, v, b) && !onlyUnboxedInBlock(f, v, b) {
					loads = append(loads, v)
				}
			}
		}
		for _, arch := range arches {
			compile := mir.CompileAMD64
			if arch == "arm64" {
				compile = mir.CompileARM64
			}
			mc, err := compile(f, enc)
			if err != nil {
				t.Fatalf("%s, %s, %s: %v", name, kind, arch, err)
			}
			locs := " " + mc.Locations()
			for _, v := range loads {
				checked[kind]++
				if !strings.Contains(locs, fmt.Sprintf(" %v:lazy", v)) {
					t.Errorf("%s, %s, %s: %v, which only its unboxing past the entry block reads, has a location:\n%s\n%s", name, kind, arch, v, f, locs)
				}
			}
		}
	}
	for _, src := range []string{
		`function f(o,n){for(let i=0;i<n;i++){const p=o.a;o.a=o.b;o.b=p;o=p}return o}`,
		`function f(a,b,c,d,n){let s0=0,s1=0,s2=0,s3=0;for(let i=0;i<n;i++){s0=(s0+i)|0;s1=(s1+s0)|0;s2=(s2^s1)|0;s3=(s3+s2)|0}return(a+b+c+d+s0+s1+s2+s3)|0}`,
	} {
		for i, p := range lowered(t, src) {
			name := fmt.Sprintf("%s (%d)", src, i)
			f, err := ssa.BuildWith(p, globals{})
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			check(name, "start", f, p)
			osr, err := osrBuilds(p, globals{})
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			for _, f := range osr {
				check(name, "loop", f, p)
			}
		}
	}
	for _, src := range genCorpus {
		for i, p := range lowered(t, src) {
			f, err := ssa.BuildWith(p, gens{})
			if err != nil {
				continue
			}
			for _, in := range p.Code {
				if in.Suspend {
					f.GenEntry = true
				}
			}
			if !f.GenEntry {
				continue
			}
			f.GenResumes = genResumes(p, f)
			check(fmt.Sprintf("%s (%d)", src, i), "resumption", f, p)
		}
	}
	if checked["start"] == 0 || checked["loop"] == 0 {
		t.Fatalf("loads unboxed past their entry block checked: %v", checked)
	}
	t.Logf("loads unboxed past their entry block checked: %v", checked)
}

// onlyUnboxedInBlock reports whether v's only operation is an unboxing in
// b itself, and some is: findLazy's rule before its chain.
func onlyUnboxedInBlock(f *ssa.Func, v *ssa.Value, b *ssa.Block) bool {
	n := 0
	for _, c := range f.Blocks {
		for _, u := range c.Values {
			for _, a := range u.Args {
				if a == v {
					if u.Op != ssa.OpUnboxF64 || c != b {
						return false
					}
					n++
				}
			}
		}
	}
	return n != 0
}

// onlyUnboxedIn reports whether v's only operation, of every block's, is
// an unboxing in entry block b or in a block b alone leads to, through
// blocks of one predecessor each and no loop's header (mir's findLazy's
// chain: the corpus has nothing there that may write the frame), and
// some is.
func onlyUnboxedIn(f *ssa.Func, v *ssa.Value, b *ssa.Block) bool {
	reached := func(c *ssa.Block) bool {
		for c != b && len(c.Preds) == 1 && !c.LoopHeader {
			c = c.Preds[0]
		}
		return c == b
	}
	n := 0
	for _, c := range f.Blocks {
		for _, u := range c.Values {
			for _, a := range u.Args {
				if a != v {
					continue
				}
				if u.Op != ssa.OpUnboxF64 || !reached(c) {
					return false
				}
				n++
			}
		}
		if c.Control == v {
			return false
		}
	}
	return n != 0
}

// Each operation consumes the preceding result. On SSE the result can
// stay in the first operand's register across all four instructions.
func TestMirTwoAddressArithmetic(t *testing.T) {
	// Serial: lowered records the program in the encoder tests' shared register-code maps.
	const src = "function f(x,y){return (((+x + +y) - +y) * +y) / +y}"
	enc := abi.Encoding{ValueSize: 16, RefOffset: 8, CanonicalNaN: 0x7ff8000000000000, StoreRef: 0x70000}
	ps := lowered(t, src)
	if len(ps) == 0 {
		t.Fatal("function was not lowered")
	}
	for _, p := range ps {
		f, err := ssa.BuildWith(p, globals{})
		if err != nil {
			t.Fatal(err)
		}
		regShape(f, p)
		ssa.Optimize(f)
		mc, err := mir.CompileAMD64With(f, enc, annotated())
		if err != nil {
			t.Fatal(err)
		}
		ops := map[string]x86asm.Op{"addf": x86asm.ADDSD, "subf": x86asm.SUBSD, "mulf": x86asm.MULSD, "divf": x86asm.DIVSD}
		for k, m := range mc.Marks {
			tag := strings.Fields(m.Tag)
			if len(tag) != 2 {
				continue
			}
			op, ok := ops[tag[1]]
			if !ok {
				continue
			}
			ins := stretch(mc, k)
			if len(ins) != 1 || ins[0].Op != op {
				t.Errorf("%s: want %v alone, got %v", m.Tag, op, ins)
			}
			delete(ops, tag[1])
		}
		if len(ops) != 0 {
			t.Fatalf("operations missing from compiled function: %v\n%s", ops, f)
		}
	}
}

// Eight parameters used as objects across two sequences of property reads
// leave more object pointers live than amd64 has registers. A spilled
// pointer can be read from the unchanged parameter's reference word; its
// guard must still check the input where the property was first read.
func TestMirSpilledObjectGuard(t *testing.T) {
	// Serial: lowered records the program in the encoder tests' shared register-code maps.
	const src = "function f(a,b,c,d,e,g,h,k){return a.x+b.x+c.x+d.x+e.x+g.x+h.x+k.x+a.y+b.y+c.y+d.y+e.y+g.y+h.y+k.y}"
	enc := abi.Encoding{ValueSize: 16, RefOffset: 8, Object: 0xfff8000000000007, StoreRef: 0x70000}
	n := 0
	for _, p := range lowered(t, src) {
		f, err := ssa.BuildWith(p, props{p: p})
		if err != nil {
			t.Fatal(err)
		}
		regShape(f, p)
		ssa.Optimize(f)
		mc, err := mir.CompileAMD64With(f, enc, annotated())
		if err != nil {
			t.Fatal(err)
		}
		locs := " " + mc.Locations()
		for i, m := range mc.Marks {
			name, op, _ := strings.Cut(m.Tag, " ")
			if op != "objectof" || !strings.Contains(locs, " "+name+":lazy ") {
				continue
			}
			n++
			guard := false
			for _, ins := range stretch(mc, i) {
				guard = guard || ins.Op == x86asm.JE || ins.Op == x86asm.JNE
			}
			if !guard {
				t.Errorf("%s lacks its exit branch: %v", m.Tag, stretch(mc, i))
			}
		}
	}
	if n == 0 {
		t.Fatal("no spilled object guard reread its parameter")
	}
}

// Both masks of each input use its int32 conversion. The double is
// still needed in the final sum. Under pressure a conversion that would
// spill can run again from its floating-point register at the mask.
func TestMirRemakesSpilledInt32(t *testing.T) {
	// Serial: lowered records the program in the encoder tests' shared register-code maps.
	const src = `function f(o,z){
		let a=+o.a,b=+o.b,c=+o.c,d=+o.d,e=+o.e,g=+o.g;
		let i=a&3,j=b&3,k=c&3,l=d&3,m=e&3,n=g&3;
		if(z)return 0;
		return (a&5)+(b&5)+(c&5)+(d&5)+(e&5)+(g&5)+
			(i+a)+(j+b)+(k+c)+(l+d)+(m+e)+(n+g)
	}`
	enc := abi.Encoding{ValueSize: 16, RefOffset: 8, StoreRef: 0x70000, CanonicalNaN: 0x7ff8000000000000}
	remade := 0
	for _, p := range lowered(t, src) {
		f, err := ssa.BuildWith(p, props{p: p})
		if err != nil {
			t.Fatal(err)
		}
		regShape(f, p)
		ssa.Optimize(f)
		mc, err := mir.CompileAMD64With(f, enc, annotated())
		if err != nil {
			t.Fatal(err)
		}
		locs := " " + mc.Locations()
		users := map[string]bool{}
		for _, b := range f.Blocks {
			for _, v := range b.Values {
				if v.Op != ssa.OpAndI32 {
					continue
				}
				x := v.Args[0]
				if x.Op == ssa.OpToInt32 && strings.Contains(locs, fmt.Sprintf(" %v:lazy ", x)) {
					users[fmt.Sprintf("%v and", v)] = true
				}
			}
		}
		for i, m := range mc.Marks {
			if !users[m.Tag] {
				continue
			}
			ins := stretch(mc, i)
			if len(ins) == 0 || ins[0].Op != x86asm.CVTTSD2SI {
				t.Errorf("%s does not convert its first operand: %v", m.Tag, ins)
			}
			remade++
		}
	}
	if remade == 0 {
		t.Fatal("no mask remade a spilled int32")
	}
}
