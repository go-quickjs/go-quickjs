package ssa

import (
	"fmt"
	"strings"
	"testing"

	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
)

// int32Phis counts f's int32 phis, and its phis of doubles a loop's
// header has.
func int32Phis(f *Func) (ints, doubles int) {
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op != OpPhi || !b.LoopHeader {
				continue
			}
			switch v.Type {
			case Int32:
				ints++
			case Float64:
				doubles++
			}
		}
	}
	return ints, doubles
}

// A loop's phi of doubles that only carries int32s is an int32 phi where
// its uses take it as one (intPhis, intPhiUses): Emscripten's counter and
// sums are; Crypto's am3 masks, x & 0x3fff and x >> 14, carried round its
// loop by its entry's phis for products with its digits, are not -- as
// int32s they had been converted to doubles at every digit, the V8
// suite's Crypto 27% slower. A sum read only after its loop is one too.
func TestIntPhisWhereTheyPay(t *testing.T) {
	for _, c := range []struct {
		src     string
		minInts int
		ints    bool
	}{
		{`function f(n){var j=0,a=1,b=2,s=0;for(j=0;(j|0)<(n|0);j=(j+1)|0){a=(a*1103+b)|0;b=(b^(a>>>7))|0;s=(s+(a&255)-(b>>29))|0}return s}`, 4, true},
		{`function f(n){var a=0,b=0,c=0,d=0,e=0;for(var i=0;(i|0)<(n|0);i=(i+1)|0){a=(a+3)|0;b=(b^a)|0;c=(c+b)|0;d=(d^c)|0;e=(e+d)|0}return e}`, 6, true},
		{`function f(t,w,x,n){var xl=x&0x3fff,xh=x>>14,c=0,i=0,j=0;while(--n>=0){var l=t[i]&0x3fff;var h=t[i++]>>14;var m=xh*l+h*xl;l=xl*l+((m&0x3fff)<<14)+w[j]+c;c=(l>>28)+(m>>14)+xh*h;w[j++]=l&0xfffffff}return c}`, 0, false},
		{`function f(n){var s=0;for(var i=0;i<n;i=(i+1)|0)s=(s+i)|0;return s}`, 2, true},
	} {
		f := lowerJS(t, c.src)
		Optimize(f)
		ints, _ := int32Phis(f)
		if c.ints && ints < c.minInts || !c.ints && ints != 0 {
			t.Errorf("%s: %d int32 phis, want %v (at least %d):\n%s", c.src, ints, c.ints, c.minInts, f)
		}
	}
}

// A loop's header's phi whose arguments are all int32s -- conversions of
// int32 results, int32 constants -- is an int32 phi whatever its uses
// (intPhiUses): Mandreel's pointer
// r = (r - 4) | 0, read as h[r - 6] once at each turn and shifted as
// (r - 2) >> 1, had been a phi of doubles for its one double use, each
// shift a double's ToInt32. A phi with a double among its arguments, a
// product by 0.5, stays one of doubles.
func TestIntPhiOfInt32sAtAHeader(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		src           string
		ints, doubles int
	}{
		{`function f(h,r0,e){var r=r0|0,s=0;do{s=(s+(h[r-6]|0)+((r-2)>>1))|0;r=(r-4)|0}while((r|0)>(e|0));return s}`, 2, 0},
		{`function f(n){var x=n*0.5,s=0;do{x=x+1.5;s=(s+(x|0))|0}while((s|0)<1000);return x}`, 1, 1},
	} {
		f := lowerJS(t, c.src)
		Optimize(f)
		if ints, doubles := int32Phis(f); ints != c.ints || doubles != c.doubles {
			t.Errorf("%s: %d int32 phis and %d of doubles at its loop's header, want %d and %d:\n%s", c.src, ints, doubles, c.ints, c.doubles, f)
		}
	}
}

// An int32 phi's number that a value after its loop takes as a value -- a
// sum stored, or returned -- is boxed there, not in the loop's header at
// every turn: the header keeps only the box its state names, which exits
// make (sinkLoopBoxes). A sum
// stored to a global after its loop, (s + e) | 0 of what a catch caught,
// had been converted and boxed at every turn: the micro-benchmarks
// try_throw, closure_counter and try_catch 15, 14 and 4% slower.
func TestIntPhiBoxesSunk(t *testing.T) {
	for _, src := range []string{
		`function f(n,o){var s=0;for(var i=0;(i|0)<(n|0);i=(i+1)|0)s=(s+i)|0;o[0]=s;return 0}`,
		`function f(n){var s=0;for(var i=0;(i|0)<(n|0);i=(i+1)|0)s=(s+i)|0;return s}`,
		`function f(n,e,o){var s=0;for(var j=0;j<n;j++)s=(s+e)|0;o[0]=s;return 0}`,
	} {
		f := lowerJS(t, src)
		Optimize(f)
		if ints, _ := int32Phis(f); ints == 0 {
			t.Fatalf("%s: no int32 phi:\n%s", src, f)
		}
		ids := 0
		for _, b := range f.Blocks {
			ids = max(ids, b.ID+1)
		}
		index := make([]int, ids)
		for i, b := range f.Blocks {
			index[b.ID] = i
		}
		// inLoop is whether b is in the loop of the header h.
		inLoop := func(h, b *Block) bool {
			in := make([]bool, len(f.Blocks))
			loopBlocks(h, in, index)
			return in[index[b.ID]]
		}
		check := func(u, a *Value) {
			h := a.Block
			if !h.LoopHeader || inLoop(h, u.Block) {
				return
			}
			conv := func(v *Value) bool {
				return v.Op == OpI32ToF64 && v.Args[0].Op == OpPhi && v.Args[0].Block == h && v.Args[0].Type == Int32
			}
			if a.Op == OpBoxF64 && len(a.Args) == 1 && conv(a.Args[0]) {
				t.Errorf("%s: v%d in b%d takes v%d of the header b%d:\n%s", src, u.ID, u.Block.ID, a.ID, h.ID, f)
			}
		}
		for _, b := range f.Blocks {
			for _, u := range b.Values {
				for _, a := range u.Args {
					check(u, a)
				}
			}
			if c := b.Control; c != nil {
				check(&Value{Block: b}, c)
			}
		}
	}
}

// lowerRegJS is the first function src declares, compiled to register
// code, lowered and built.
func lowerRegJS(t *testing.T, src string) *Func {
	t.Helper()
	fn := compiledFunctionForTest(t, src)
	if fn.Reg == nil {
		t.Fatalf("%s: no register code", src)
	}
	p, err := jitcompile.LowerReg(fn.RegCode(), fn)
	if err != nil {
		t.Fatal(err)
	}
	f, err := Build(p)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// A loop's int32 read after it reaches the exit of register code's loop,
// which tests at its end, through a phi of the turn's value and the one
// before the first turn: that phi is an int32 phi, converted after it,
// not its argument converted in the test's block at every turn: the
// micro-benchmark try_catch's sum, read after its loop, had cost one
// conversion a turn.
func TestIntPhiAtRotatedLoopExit(t *testing.T) {
	for _, src := range []string{
		`function f(n){var i,s=0;for(i=0;i<n;i++){try{s=(s+i)|0}catch(e){s=0}}g=s;return n}`,
		`function f(n){var s=0;for(var i=0;i<n;i++)s=(s+i)|0;return s}`,
	} {
		f := lowerRegJS(t, src)
		Optimize(f)
		if err := Check(f); err != nil {
			t.Fatal(err)
		}
		ids := 0
		for _, b := range f.Blocks {
			ids = max(ids, b.ID+1)
		}
		index := make([]int, ids)
		for i, b := range f.Blocks {
			index[b.ID] = i
		}
		in := make([]bool, len(f.Blocks))
		for _, h := range f.Blocks {
			if h.LoopHeader {
				loopBlocks(h, in, index)
			}
		}
		// Each conversion in a loop's block has a use there.
		used := map[*Value]bool{}
		for _, b := range f.Blocks {
			for _, u := range b.Values {
				for i, a := range u.Args {
					at := b
					if u.Op == OpPhi {
						at = b.Preds[i]
						if !in[index[b.ID]] {
							continue
						}
					}
					if in[index[at.ID]] {
						used[a] = true
					}
				}
			}
			if c := b.Control; c != nil && in[index[b.ID]] {
				used[c] = true
			}
		}
		for _, b := range f.Blocks {
			if !in[index[b.ID]] {
				continue
			}
			for _, v := range b.Values {
				if v.Op == OpI32ToF64 && !used[v] {
					t.Errorf("%s: v%d in the loop's b%d is used only after the loop:\n%s", src, v.ID, b.ID, f)
				}
			}
		}
	}
}

// A number made in a loop's block past its header and used only after the
// loop -- a try's sum, which every turn's way and its handler's entry
// meet at the loop's test, a sum of an if's two ways, a value the last
// block makes where the loop goes out of it -- is converted and boxed
// where it is used, not at every turn (sinkLoopBoxes): the box in the
// loop is its frame states' alone, which exits make. Unpeeled, the
// micro-benchmark try_catch's loop converted and boxed its sum at every
// turn, a half slower than its peeled build, whose exit met the copy's:
// it was the code entered at the loop's header, whose exit only the
// loop's last block reaches.
func TestLoopBoxesSunkPastTheHeader(t *testing.T) {
	t.Parallel()
	for _, src := range []string{
		`function f(n){var i,s=0;for(i=0;i<n;i++){try{s=(s+i)|0}catch(e){s=0}}return s}`,
		`function f(n){var i,s=0;for(i=0;i<n;i++){try{throw i}catch(e){s=(s+e)|0}}return s}`,
		`function f(a,n){var s=0,i;for(i=0;i<n;i++){if(a[i]>0)s=(s+a[i])|0;else s=(s-1)|0}return s}`,
	} {
		p := lowerRegProgram(t, src)
		f, err := Build(p)
		if err != nil {
			t.Fatal(err)
		}
		// The function's code, whose loop's exit meets the test before
		// its first turn, and the code entered at the loop's header (on-
		// stack replacement), whose exit is the loop's last block's alone.
		builds := append(osrBuilds(t, p, nil), f)
		if len(builds) < 2 {
			t.Fatalf("%s: no code for the loop", src)
		}
		for _, f := range builds {
			loopBoxesSunk(t, src, f)
		}
	}
}

// loopBoxesSunk is TestLoopBoxesSunkPastTheHeader's check of f, the code
// of src.
func loopBoxesSunk(t *testing.T, src string, f *Func) {
	t.Helper()
	Optimize(f)
	if err := Check(f); err != nil {
		t.Fatal(err)
	}
	ids := 0
	for _, b := range f.Blocks {
		ids = max(ids, b.ID+1)
	}
	index := make([]int, ids)
	for i, b := range f.Blocks {
		index[b.ID] = i
	}
	in := make([]bool, len(f.Blocks))
	loops := 0
	for _, h := range f.Blocks {
		if h.LoopHeader {
			loopBlocks(h, in, index)
			loops++
		}
	}
	if loops == 0 {
		t.Fatalf("%s: no loop:\n%s", src, f)
	}
	// By value: whether a value of the loop's blocks, or a phi's
	// edge from one, uses it (inside), and whether one after the
	// loop does (after).
	inside, after := map[*Value]bool{}, map[*Value]bool{}
	for _, b := range f.Blocks {
		for _, u := range b.Values {
			for i, a := range u.Args {
				at := b
				if u.Op == OpPhi {
					at = b.Preds[i]
				}
				if in[index[at.ID]] {
					inside[a] = true
				} else {
					after[a] = true
				}
			}
		}
		if c := b.Control; c != nil {
			if in[index[b.ID]] {
				inside[c] = true
			} else {
				after[c] = true
			}
		}
	}
	sunk := false
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op != OpBoxF64 && v.Op != OpI32ToF64 {
				continue
			}
			if in[index[b.ID]] && after[v] && !inside[v] {
				t.Errorf("%s: v%d in the loop's b%d is used only after the loop:\n%s", src, v.ID, b.ID, f)
			}
			sunk = sunk || !in[index[b.ID]] && after[v]
		}
	}
	if !sunk {
		t.Errorf("%s: no number boxed after the loop:\n%s", src, f)
	}
}

// Equality of boxed numbers can compare their integer operands while
// both are in the same signed or unsigned 32-bit range.
func TestEqualityOfInt32Numbers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		expr string
		op   Op
	}{
		{"(x & 4) !== 0", OpCmpI32},
		{"4294967295 === (x >>> 0)", OpCmpI32},
		{"(x | 0) === (y >>> 0)", OpCmpF64},
		{"(x | 0) === 4294967295", OpCmpF64},
	} {
		f := lowerRegJS(t, "function f(x,y){ return "+tc.expr+" }")
		Optimize(f)
		found := false
		for _, b := range f.Blocks {
			for _, v := range b.Values {
				found = found || v.Op == tc.op
			}
		}
		if !found {
			t.Errorf("%s: want %v\n%s", tc.expr, tc.op, f)
		}
	}
}

// intPhiUses only needs loop-membership sets for loop headers: a
// non-header phi's block has no back edges, so checking membership in
// it must not allocate a block-set slice per diamond merge block.
func TestIntPhiUsesNoNonHeaderLoopSets(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	b.WriteString("function f(a, rounds) {\nvar s = a | 0, t = 0;\nfor (var r = 0; r < rounds; r++) {\n")
	for i := range 2500 {
		fmt.Fprintf(&b, "if (s & 1) { s = (s + 1) | 0; } else { s = (s ^ %d) | 0; }\n", i)
		b.WriteString("t = (t + s * s) | 0;\n")
	}
	b.WriteString("}\nreturn s + ':' + t;\n}\n")
	fn := compiledFunctionForTest(t, b.String())
	p, err := jitcompile.LowerReg(fn.RegCode(), fn)
	if err != nil {
		t.Fatal(err)
	}
	var ws Workspace
	f, err := BuildIn(&ws, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	Optimize(f)
	if err := Check(f); err != nil {
		t.Fatal(err)
	}
	if got := ws.bools.Bytes(); got > 4<<20 {
		t.Fatalf("ws.bools.Bytes() = %d (%d blocks), want <= 4 MiB", got, len(f.Blocks))
	}
}
