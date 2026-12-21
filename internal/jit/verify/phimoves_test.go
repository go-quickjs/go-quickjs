//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package verify

import (
	"fmt"
	"math/bits"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/arch/x86/x86asm"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/jit/mir"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// moveCorpus is loops whose values go round through more than one phi: a
// try statement's body has an edge of its own to the update, as
// microbench_extra.js's try_catch has; loops of several variables; for...of
// loops whose steps Go makes (stepping).
var moveCorpus = []string{
	`function f(n){var i,s=0;for(i=0;i<n;i++){try{s=(s+i)|0}catch(e){s=0}}return s}`,
	`function f(n){let a=0,b=1,c=2;for(let i=0;i<n;i++){const t=a;a=b;b=c;c=(t+b)|0}return a+b+c}`,
	`function f(n){let s=0,t=0;for(let i=0;i<n;i++){if(i&1){s+=i}else{t+=i}}return s-t}`,
	`function f(x,y){let a=x,b=y;while(b!==null){if(a===null)return true;a=a.next;b=b.next}return false}`,
	`function f(a,n){let s=0;for(let j=0;j<n;j++){for(const x of a)s+=x}return s}`,
	// microbench.js's array_write.
	`function array_write(n){var tab,len,i,j;tab=[];len=10;for(i=0;i<len;i++)tab[i]=i;for(j=0;j<n;j++){tab[0]=j;tab[1]=j;tab[2]=j;tab[3]=j;tab[4]=j;tab[5]=j;tab[6]=j;tab[7]=j;tab[8]=j;tab[9]=j}return len*n}`,
	// microbench.js's array_for_of.
	`var global_res;function array_for_of(n){var r,i,j,sum,len=100;r=[];for(i=0;i<len;i++)r[i]=i;for(j=0;j<n;j++){sum=0;for(i of r){sum+=i}global_res=sum}return n*len}`,
}

// stepping is props whose loops' steps Go makes from native code (a call
// of Go, ssa.CallSite's Step), as the VM's for...of loops' over arrays.
type stepping struct{ props }

func (stepping) GoCalls() bool { return true }

// edgeMoves counts the register-to-register moves in the code's stretches
// for edges (mir's phiMoves), and in those of edges into a loop's header.
func edgeMoves(f *ssa.Func, mc *mir.Code) (all, loops int) {
	headers := map[string]bool{}
	for _, b := range f.Blocks {
		if b.LoopHeader {
			headers[fmt.Sprintf("b%d", b.ID)] = true
		}
	}
	for k, m := range mc.Marks {
		if !strings.HasPrefix(m.Tag, "edge ") {
			continue
		}
		end := mc.Text
		if k+1 < len(mc.Marks) {
			end = min(end, mc.Marks[k+1].Off)
		}
		to := m.Tag[strings.Index(m.Tag, "->")+2:]
		for _, in := range insts(mc.Bytes, m.Off, end) {
			_, r0 := in.Args[0].(x86asm.Reg)
			_, r1 := in.Args[1].(x86asm.Reg)
			if (in.Op == x86asm.MOV || in.Op == x86asm.MOVAPD) && r0 && r1 {
				all++
				if headers[to] {
					loops++
				}
			}
		}
	}
	return all, loops
}

// A phi and its arguments are coalesced where their intervals do not meet
// (mir's allocate: group), so that a value carried round a loop through two
// phis -- try_catch's sum, through the update's block and the header --
// keeps one register through them: the edges' moves drop, with no more
// spills than the allocator made without the groups (the groups take no
// register an interval would have had), and what the loops run of moves,
// spill slots' reads and writes and frame slots' reads, weighed by their
// depth (loopTraffic), stays within its record.
func TestMirPhisCoalesced(t *testing.T) {
	enc := abi.Encoding{ValueSize: 16, NumOffset: 0, RefOffset: 8,
		Undefined: 0xFFF8000000000001, Null: 0xFFF8000000000002, True: 0xFFF8000000000103,
		False: 0xFFF8000000000003, Uninitialized: 0xFFF8000000000008, CanonicalNaN: 0x7FF8000000000000,
		Object: 0xFFF8000000000007, Mega: true, UndefinedCell: 0x60000, StoreRef: 0x70000, WriteBarrier: 0x71000}
	// Each function with its loops peeled, as the builder peels them, and
	// with none (ir.Program's Bytes cleared, which peeling bounds a loop
	// by): the totals below are of the unpeeled code, the code they were
	// recorded on; peeled, the moves on the edges a loop's turn runs are
	// held per edge.
	total, loops, spills := 0, 0, 0
	inLoop, inLoopEdges := 0, 0
	traffic := 0
	for _, src := range append(append(moveCorpus, jsCorpus...), keepCorpus...) {
		for i, p := range lowered(t, src) {
			unpeeled := *p
			unpeeled.Bytes = nil
			for _, q := range []*ir.Program{&unpeeled, p} {
				peeled := q == p
				f, err := ssa.BuildWith(q, stepping{props{p: p}})
				if err != nil {
					continue
				}
				regShape(f, q)
				ssa.Optimize(f)
				mc, err := mir.CompileAMD64With(f, enc, annotated())
				if err != nil {
					t.Fatalf("%s (%d): %v", src, i, err)
				}
				a, l := edgeMoves(f, mc)
				if peeled {
					m, e := loopEdgeMoves(f, mc)
					inLoop, inLoopEdges = inLoop+m, inLoopEdges+e
				} else {
					total, loops = total+a, loops+l
				}
				if src == moveCorpus[0] || src == moveCorpus[3] {
					// try_catch's loop, and List's walk: the sum and the
					// counter, or the two tails, each one move at most.
					if a > 2 {
						t.Errorf("%s (%d): %d moves on its edges, not 2", src, i, a)
					}
				}
				if strings.HasPrefix(src, "function array_write") && a > 6 {
					// Groups that vie for registers: a register spoken for
					// only where a waiting group's member would find it taken
					// had put 27 moves on its edges (allocate's spoken).
					t.Errorf("%s (%d): %d moves on its edges, not 6", src, i, a)
				}
				if src == moveCorpus[len(moveCorpus)-1] && a > 3 {
					// array_for_of: two groups, its sum's and its iterator's,
					// that waited for one register had put the iterator through
					// a move on both its inner loop's edges (5); so had a value
					// taking, by its hint from an entry's edge, the register of
					// the iterator's group.
					t.Errorf("%s (%d): %d moves on its edges, not 3", src, i, a)
				}
				if !peeled {
					spills += strings.Count(mc.Locations(), "spill")
					traffic += loopTraffic(f, mc)
				}
				if testing.Verbose() {
					t.Logf("%3d edge moves, %3d into headers, %2d spilled, peeled %v: %s (%d)", a, l, strings.Count(mc.Locations(), "spill"), peeled, src, i)
				}
			}
		}
	}
	t.Logf("%d edge moves, %d into loop headers, %d values spilled, loop traffic %d", total, loops, spills, traffic)
	// Without the groups, at 77173866: 507 edge moves, 283 into headers,
	// 37 values spilled; with them, 150, 123, 37. With the lowering for
	// native callers taking try statements and cursors (8a5c0ab..6a76211),
	// three functions more have a callee's program, each as the same
	// function's own, which the bounds above check: 156, 128, 37. With
	// values kept where they are made (ssa's keepAcrossStores), not before
	// each store, the keep corpus's loops spill 9 values in all where they
	// had 37, at two moves more on one loop's edges -- a phi kept, as
	// well as the value it carries: 160, 132, 9. With int32 phis (ssa's
	// intPhis), the loop that rotates three variables, a = b, b = c,
	// c = (t + b) | 0, carries them in general registers, one move more
	// at its back edge in each of its three lowerings, where each turn had
	// converted c to an int32 and back, five instructions and a branch
	// (the entries' loads read for their unboxings alone, mir's findLazy,
	// had taken the total to 156, 130 into headers): 159, 133, 9.
	// Register code's programs (the compile package's LowerReg), two
	// lowerings of each function, and loops that test at their foot, their test copied before them: 106,
	// 70, 12. The keep corpus spills its 8 as before; the loop of
	// x=-0,y=NaN,z=Infinity none, where it had spilled 1; and
	// array_for_of 2 in each lowering, where it had none: its inner loop
	// is one register instruction at its header, iter_next's step, a call
	// of Go, across which its values -- the array, the cursor, the
	// cursor's call's cell and the constants' source among them, all
	// phis there -- outlive the call, in more registers than are free.
	// With no entry after an element's write until Go goes on there
	// (ssa's plan), array_write's loops and the loop of s += a[i]*b[i],
	// a[i] += 1, b[i] -= a[i] are each one block, no longer a block for
	// each write joined with its entry: the same moves a turn, one and
	// two, made on the back edge into the header instead of an edge
	// within the loop, and in each lowering, so 6 more into headers, at
	// 106 in all as before. The loops run fewer instructions a turn
	// with them -- array_write's inner loop 302 where it ran 419, one
	// check that tab is an array where it made ten; the other 248 where
	// it ran 270 -- and have no entries' blocks: 106, 76, 12. With a
	// function's code entered at its start alone, its loops' headers no
	// entries, unpeeled: 102, 68, 12. With the scan weighing what a
	// free register costs at the calls an interval lives across against
	// its slot (mir's callSaves), the two for...of loops' outer values --
	// the array, the bound, the counter, the outer phi -- and the
	// iterator its call reads each turn go to their slots, where the
	// inner loop's call of Go had saved and restored them at every turn:
	// 104, 66, 28 -- more values spilled with no fewer registers free, as
	// the allocator now spills by which as well as by how many -- and the
	// loops' traffic (loopTraffic) 8,199 where it was 18,843, the inner
	// loops' turns 9 instructions and 9 memory operands fewer in
	// f(a,n)'s. The traffic is what the bound holds. With a phi and an
	// input made of it at its last use joined where they meet there alone
	// (mir's allocate, touches): 34, 12, 26, traffic 1,243, where they were
	// 38, 14, 26 and 1,277.
	if total > 108 || loops > 76 || spills > 30 || traffic > 8400 {
		t.Errorf("%d edge moves, %d into loop headers, %d values spilled, loop traffic %d: want at most 108, 76, 30, 8400", total, loops, spills, traffic)
	}
	// Peeled, a loop's first turn is a copy of its body before it, whose
	// values meet the loop's at the header and at the exits: the moves on
	// the exits' edges, run once a loop, are new code, and those on the
	// edges inside loops, which each turn runs (loopEdgeMoves), are held
	// per edge. They were 92 on 98 edges, where the unpeeled code has 80
	// on 88: the peeled turn makes the checks of what the loop does not
	// change -- f(o,p,n)'s objectof(p) and p.x's cell -- once, and those
	// values, live through the loop, took the register of a header phi's
	// group under the pressure (two moves a turn more, two checks a turn
	// fewer), which is the allocator's to give to the group and split or
	// spill the invariant around the loop instead. With the outer values
	// of the for...of loops in their slots (above), 98 on 102: the edges
	// leaving each inner loop for the outer loop's header, taken once an
	// outer turn, load two of them back through a register, three moves
	// on f(a,n)'s; the inner loops' edges move what they moved. With a
	// phi and an input made of it at its last use joined (above), 22 on
	// 90, where they were 30.
	t.Logf("peeled: %d moves on %d edges inside loops", inLoop, inLoopEdges)
	if inLoopEdges == 0 || inLoop*102 > 98*inLoopEdges {
		t.Errorf("peeled: %d moves on %d edges inside loops: want at most 98 on 102", inLoop, inLoopEdges)
	}
}

// loopTraffic is what the code's loops run of the allocation's own
// traffic: the register-to-register moves on its edges (mir's phiMoves),
// and its reads and writes of the spill slots, the calls' saves among
// them, and of the frame's slots (a parameter read where it is used),
// each weighed as the block or edge it is in runs -- 16 for each loop
// holding it, at most three, as the allocator weighs them -- and none in
// cold paths and exits, which a turn does not run.
func loopTraffic(f *ssa.Func, mc *mir.Code) int {
	in := loopMasks(f)
	id := func(s string) int { n, _ := strconv.Atoi(strings.TrimPrefix(s, "b")); return n }
	weight := func(m uint64) int { return [4]int{1, 16, 256, 4096}[min(bits.OnesCount64(m), 3)] }
	total, w, edge := 0, 1, false
	for k, m := range mc.Marks {
		tag := strings.Fields(m.Tag)
		switch {
		case tag[0] == "edge":
			ends := strings.Split(tag[1], "->")
			w, edge = weight(in[id(ends[0])]&in[id(ends[1])]), true
		case tag[0] == "cold" || tag[0] == "exit" || tag[0] == "routine":
			w, edge = 0, false
		case strings.HasPrefix(tag[0], "b"):
			w, edge = weight(in[id(tag[0])]), false
		}
		if w == 0 {
			continue
		}
		end := mc.Text
		if k+1 < len(mc.Marks) {
			end = min(end, mc.Marks[k+1].Off)
		}
		for _, in := range insts(mc.Bytes, m.Off, end) {
			_, r0 := in.Args[0].(x86asm.Reg)
			_, r1 := in.Args[1].(x86asm.Reg)
			if edge && (in.Op == x86asm.MOV || in.Op == x86asm.MOVAPD) && r0 && r1 {
				total += w
				continue
			}
			if in.Op == x86asm.LEA {
				continue
			}
			for _, a := range in.Args {
				// The spill slots and the saves are the frame's, as its other
				// slots, from the operands' register.
				if mem, ok := a.(x86asm.Mem); ok && mem.Index == 0 && mem.Base == x86asm.RSI {
					total += w
				}
			}
		}
	}
	return total
}

// loopEdgeMoves counts the register-to-register moves on the edges of mc
// whose two ends are in one loop (loopMasks), which each of its turns
// runs, and those edges.
func loopEdgeMoves(f *ssa.Func, mc *mir.Code) (moves, edges int) {
	in := loopMasks(f)
	id := func(s string) int { n, _ := strconv.Atoi(strings.TrimPrefix(s, "b")); return n }
	for k, m := range mc.Marks {
		if !strings.HasPrefix(m.Tag, "edge ") {
			continue
		}
		ends := strings.Split(strings.Fields(m.Tag)[1], "->")
		if in[id(ends[0])]&in[id(ends[1])] == 0 {
			continue
		}
		edges++
		end := mc.Text
		if k+1 < len(mc.Marks) {
			end = min(end, mc.Marks[k+1].Off)
		}
		for _, in := range insts(mc.Bytes, m.Off, end) {
			_, r0 := in.Args[0].(x86asm.Reg)
			_, r1 := in.Args[1].(x86asm.Reg)
			if (in.Op == x86asm.MOV || in.Op == x86asm.MOVAPD) && r0 && r1 {
				moves++
			}
		}
	}
	return moves, edges
}
