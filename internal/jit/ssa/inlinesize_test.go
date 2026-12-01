package ssa

import (
	"slices"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// inlineSizeProgram is a straight program of n instructions, the last a
// return: register code's (Origin, Regs) of size bytes where size is
// positive, a slot program otherwise.
func inlineSizeProgram(n, size int) *ir.Program {
	p := &ir.Program{Locals: 3}
	for i := range n - 1 {
		p.Code = append(p.Code, ir.Instruction{Op: ir.Binary, Operator: ir.Add, Left: ir.Slot(0), Right: ir.Slot(1), Dest: 2})
		p.Maps = append(p.Maps, ir.StateMap{PC: uint32(i)})
	}
	p.Code = append(p.Code, ir.Instruction{Op: ir.Return, Left: ir.Slot(2)})
	p.Maps = append(p.Maps, ir.StateMap{PC: uint32(n - 1)})
	if size > 0 {
		p.Regs = 3
		for i := range n {
			p.Origin = append(p.Origin, uint32(i))
		}
		p.Size = size
	}
	return p
}

// Inlining's bounds are bytes of V8's bytecode: a register program's size
// is its estimate of them (ir.Program's Size), whatever its instructions;
// a slot program's instructions count 2.6 each, as the stack bytecode's
// the bounds were first set in: the largest callee inlined is V8's 460
// bytes, 177 slot instructions, the largest small one V8's 30 bytes.
func TestInlineSizeRegister(t *testing.T) {
	for _, c := range []struct {
		n, bytes int
		size     int
		ok       bool
	}{
		{177, 0, 460, true}, {178, 0, 463, false},
		{10, maxInline, maxInline, true}, {10, maxInline + 1, maxInline + 1, false},
		{60, 30, 30, true},
	} {
		p := inlineSizeProgram(c.n, c.bytes)
		if err := p.Validate(); err != nil {
			t.Fatalf("%d instructions, %d bytes: %v", c.n, c.bytes, err)
		}
		if got := inlineSize(p); got != c.size {
			t.Errorf("%d instructions, %d bytes: size %d, want %d", c.n, c.bytes, got, c.size)
		}
		if _, ok := InlineCalls(p); ok != c.ok {
			t.Errorf("%d instructions, %d bytes: inlinable %v, want %v", c.n, c.bytes, ok, c.ok)
		}
	}
	// Past a function's budget, a small callee only: 30 bytes are, 31 are
	// not; and small callees are counted apart, so that they leave the
	// budget to the others.
	full := inlineBudget{inlined: maxInlineTotal, all: maxInlineTotal}
	if small, big := inlineSize(inlineSizeProgram(4, 30)), inlineSize(inlineSizeProgram(4, 31)); !full.fits(small, 0, false) || full.fits(big, 0, false) {
		t.Errorf("past the budget: 30 bytes fit %v, 31 %v; want true, false", full.fits(small, 0, false), full.fits(big, 0, false))
	}
	var b inlineBudget
	b.charge(30, 0, false)
	if b != (inlineBudget{smalls: 30, all: 30}) {
		t.Errorf("a small callee counted as %+v, want it counted apart", b)
	}
	// A callee is taken where the budget holds a fifth more than its size
	// (inlineReserve), rounded down as V8's Finalize casts it to an int:
	// 767 bytes of 920 (920.4), not 768 (921.6).
	for _, c := range []struct {
		n  int
		ok bool
	}{{766, true}, {767, true}, {768, false}} {
		var b inlineBudget
		if b.fits(c.n, 0, false) != c.ok {
			t.Errorf("%d bytes fit %v, want %v", c.n, b.fits(c.n, 0, false), c.ok)
		}
	}
	// A callee is priced by its own size and what its own code inlined
	// (InlineSite's Inlined), as V8 prices a candidate with its optimized
	// code's inlined bytecode, and charged its own size alone: 20 bytes
	// whose code inlined 20 are 40, not small past the budget; with none,
	// small. Its callees are charged as each is inlined after it.
	b = inlineBudget{inlined: 900, all: 900}
	if !b.fits(20, 0, false) || b.fits(20, 20, false) {
		t.Errorf("20 bytes past the budget: fit %v alone, %v with 20 its code inlined; want true, false", b.fits(20, 0, false), b.fits(20, 20, false))
	}
	b = inlineBudget{}
	b.charge(400, 300, false)
	if b != (inlineBudget{inlined: 400, all: 400}) {
		t.Errorf("400 bytes whose code inlined 300 counted as %+v, want their own size", b)
	}
	// At a call that passes a number no small integer is, a callee is
	// small by its own size up to 75 bytes, V8's
	// max_inlined_bytecode_size_small_with_heapnum_in_out: 75 are, past
	// the budget, 76 are not, nor 75 at another call.
	for _, c := range []struct {
		n       int
		numbers bool
		ok      bool
	}{{75, true, true}, {76, true, false}, {75, false, false}} {
		b := inlineBudget{inlined: maxInlineTotal, all: maxInlineTotal}
		if b.fits(c.n, 0, c.numbers) != c.ok {
			t.Errorf("%d bytes, numbers %v: fit %v, want %v", c.n, c.numbers, !c.ok, c.ok)
		}
	}
}

// inlineSizeV8 are functions of the benchmarks' and of shapes inlining
// meets, with the length of V8 14.6's bytecode for each (node
// --print-bytecode): EarleyBoyer's sc_assq, Crypto's am3, AWFY's
// Vector.forEach and isShorterThan, the loop of jit_given_test.go's
// Vec.scaled.
var inlineSizeV8 = []struct {
	name, src string
	v8        int
}{
	{"sc_assq", `function sc_assq(o, al) { while (al !== null) { if (al.car.car === o) return al.car; al = al.cdr; } return false; }`, 39},
	{"scaled", `class Vec { scaled(k) { let s = 0; for (let i = this.firstIdx; i < this.lastIdx; i += 1) { s += this.storage[i] * k } return s } }`, 53},
	{"am3", `function am3(i,x,w,j,c,n) {
		var this_array = this.array;
		var w_array    = w.array;
		var xl = x&0x3fff, xh = x>>14;
		while(--n >= 0) {
			var l = this_array[i]&0x3fff;
			var h = this_array[i++]>>14;
			var m = xh*l+h*xl;
			l = xl*l+((m&0x3fff)<<14)+w_array[j]+c;
			c = (l>>28)+(m>>14)+xh*h;
			w_array[j++] = l&0xfffffff;
		}
		return c;
	}`, 174},
	{"leaf", `function leaf(c, n) { var s = 0; for (var i = 0; i < n; i++) { s = (s * 3 + i) | 0; c.n++; } return s; }`, 49},
	{"tiny", `function tiny(o) { return o.a + o.b }`, 13},
	{"mid", `function mid(o) { return (o.a + o.b) * (o.c - o.a) + (o.b ^ o.c) }`, 45},
	{"big", `function big(o) { return (o.a + o.b * 3 - o.c) * (o.b - o.a) + (o.c ^ o.a) - (o.a | o.c) * o.b + (o.c - o.b) }`, 96},
	{"get", `function get(idx) { if (idx >= this.size) { return undefined; } return this.storage[this.first + idx]; }`, 31},
	{"append", `function append(elem) { if (this.size >= this.storage.length) { this.grow(); } this.storage[this.size++] = elem; }`, 56},
	{"dot", `function dot(o) { return this.x * o.x + this.y * o.y + this.z * o.z }`, 45},
	{"minus", `function minus(o) { return new V(this.x - o.x, this.y - o.y, this.z - o.z) }`, 51},
	{"isShorterThan", `function isShorterThan(x, y) { let xTail = x, yTail = y; while (yTail !== null) { if (xTail === null) { return true; } xTail = xTail.next; yTail = yTail.next; } return false; }`, 34},
	{"hash", `function hash(s) { var h = 0; for (var i = 0; i < s.length; i++) h = (h * 31 + s.charCodeAt(i)) | 0; return h; }`, 49},
	{"sum", `function sum(a) { let s = 0; for (const x of a) s += x; return s; }`, 131},
	{"forEach", `function forEach(fn) { for (let i = this.firstIdx; i < this.lastIdx; i++) { fn(this.storage[i]); } }`, 41},
}

// inlineSizeOf is the size inlining counts of the function named name in
// src, compiled as a script, as its register program's lowering for a
// callee has it.
func inlineSizeOf(t *testing.T, name, src string) int {
	t.Helper()
	prog, err := parser.Parse(src, parser.Options{})
	if err != nil {
		t.Fatal(err)
	}
	top, err := compiler.Compile(prog, compiler.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var find func(fn *bytecode.Function) *bytecode.Function
	find = func(fn *bytecode.Function) *bytecode.Function {
		if fn.Name == name {
			return fn
		}
		for _, c := range fn.Constants {
			if c.Kind == bytecode.ConstFunction && c.Fn != nil {
				if f := find(c.Fn); f != nil {
					return f
				}
			}
		}
		return nil
	}
	fn := find(top)
	if fn == nil {
		t.Fatalf("no function %s", name)
	}
	p, err := jitcompile.LowerRegInline(fn.RegCode(), fn)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if n := jitcompile.InlineSize(fn.RegCode()); n != inlineSize(p) {
		t.Fatalf("%s: InlineSize %d, its program's %d", name, n, inlineSize(p))
	}
	return inlineSize(p)
}

// A register program's size is V8's bytecode length, estimated: within a
// half of it each, the median within a tenth; on V8's side of each bound
// -- a small callee's, a callee's, a loop's (maxInlineLoop) -- where V8's
// length is a quarter away from it; and the three callees the loop bound
// was set on where it was: sc_assq and scaled inlined, am3 not.
func TestInlineSizeMatchesV8(t *testing.T) {
	var ratios []float64
	sizes := map[string]int{}
	for _, c := range inlineSizeV8 {
		n := inlineSizeOf(t, c.name, c.src)
		sizes[c.name] = n
		r := float64(n) / float64(c.v8)
		ratios = append(ratios, r)
		if r < 2.0/3 || r > 1.5 {
			t.Errorf("%s: size %d, V8's %d", c.name, n, c.v8)
		}
		for _, bound := range []int{maxInlineSmall, maxInlineLoop, maxInline} {
			if c.v8*4 < bound*3 && n > bound || c.v8*3 > bound*4 && n <= bound {
				t.Errorf("%s: size %d, V8's %d, on the other side of %d", c.name, n, c.v8, bound)
			}
		}
	}
	slices.Sort(ratios)
	if m := ratios[len(ratios)/2]; m < 0.9 || m > 1.1 {
		t.Errorf("median size %.2f of V8's", m)
	}
	if sizes["sc_assq"] > maxInlineLoop || sizes["scaled"] > maxInlineLoop || sizes["am3"] <= maxInlineLoop {
		t.Errorf("sc_assq %d, scaled %d, am3 %d: want the first two within %d, am3 past it", sizes["sc_assq"], sizes["scaled"], sizes["am3"], maxInlineLoop)
	}
}
