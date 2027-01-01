package ssa

import (
	"math/rand/v2"
	"strings"
	"testing"

	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
)

type peelPropertyFeedback struct {
	knowsNothing
	properties, strings int
}

func (f *peelPropertyFeedback) Property(int) (PropertySite, bool) {
	f.properties++
	return PropertySite{Shape: 0x10000}, true
}

func (f *peelPropertyFeedback) StringProperty(int) (PropertySite, bool) {
	f.strings++
	return PropertySite{}, false
}

// Both turns of a peeled callee use one site's answers, including answers
// first asked after the copy was planned. A copy of a copy shares them too,
// and a change to the copy property gives leaves the answer kept as it is.
func TestPeelSharesPropertyAnswers(t *testing.T) {
	for _, first := range []string{"original", "copy"} {
		t.Run(first, func(t *testing.T) {
			fb := &peelPropertyFeedback{}
			p := &ir.Program{Code: []ir.Instruction{{Op: ir.ReferenceRead}}}
			fr := &frame{p: p, fb: fb}
			b := builder{f: &Func{}}
			cp := b.cloneOne(fr, nil)
			frames := []*frame{fr, cp, b.cloneOne(cp, nil)}
			if first == "copy" {
				frames[0], frames[1] = frames[1], frames[0]
			}
			for _, x := range frames {
				b.enter(x)
				s, ok := b.property(0)
				if !ok || s.Shape != 0x10000 {
					t.Fatalf("property answer changed: %+v, %v", s, ok)
				}
				s.Shape = 0 // Translation may adjust its copy's shape.
				if cached, ok := b.propertyAt(0); !ok || cached.Shape != 0x10000 {
					t.Fatal("translation changed the shared property answer")
				}
				if _, ok := b.stringProperty(0); ok {
					t.Fatal("a missing string property became known")
				}
			}
			if fb.properties != 1 || fb.strings != 1 {
				t.Fatalf("property asked %d times, string property %d; want one each", fb.properties, fb.strings)
			}
		})
	}
}

// lowerRegProgram is the first function src declares, compiled to register
// code and lowered.
func lowerRegProgram(t *testing.T, src string) *ir.Program {
	t.Helper()
	fn := compiledFunctionForTest(t, src)
	if fn.Reg == nil {
		t.Fatalf("%s: no register code", src)
	}
	p, err := jitcompile.LowerReg(fn.RegCode(), fn)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

const nestSrc = `function f(x, x0, n, w, a) {
	for (var t = 0; t < n; t++)
		for (var j = 1; j < w - 1; j++)
			for (var i = 1; i < w - 1; i++)
				x[j * w + i] = x0[j * w + i] * a
}`

// Code for a loop of a nest, built from its header, leaves at the header of
// each loop around it: their back edges are exits to the interpreter's
// state at their headers, as a poll's (ir.BudgetExit), and nothing before
// the code's header is built. Its header is reached by its entry and its
// own back edges alone, which makes it the code's outermost loop.
func TestOSRLeavesAtOuterHeaders(t *testing.T) {
	p := lowerRegProgram(t, nestSrc)
	headers := map[int]bool{}
	for pc, in := range p.Code {
		if (in.Op == ir.Jump || in.Op == ir.Branch) && in.Target <= pc {
			headers[int(p.Maps[in.Target].PC)] = true
		}
	}
	if len(headers) != 3 {
		t.Fatalf("%d loops, want 3", len(headers))
	}
	for _, f := range osrBuilds(t, p, nil) {
		at := f.FrameAt
		leaves := 0
		for _, b := range f.Blocks {
			if b.PC < 0 {
				continue
			}
			if rpc := int(p.Maps[b.PC].PC); rpc < at {
				if b.Kind != BlockExit || b.ExitKind != ir.BudgetExit || !headers[int(b.State.PC)] || int(b.State.PC) >= at {
					t.Errorf("code for the loop at r%d: b%d at r%d is built:\n%s", at, b.ID, rpc, f)
				}
				leaves++
			}
			if !b.LoopHeader || int(p.Maps[b.PC].PC) != at {
				continue
			}
			for i, pr := range b.Preds {
				if pr.PC >= 0 && !b.Backedge[i] && !peeledEdge(pr, b) {
					t.Errorf("code for the loop at r%d: its header b%d is reached from b%d, no back edge:\n%s", at, b.ID, pr.ID, f)
				}
			}
		}
		// The outer loop's code has none to leave; the middle's leaves at
		// the outer's header, the inner's at both.
		want := 0
		for h := range headers {
			if h < at {
				want++
			}
		}
		if leaves != want {
			t.Errorf("code for the loop at r%d leaves at %d headers, want %d:\n%s", at, leaves, want, f)
		}
	}
}

// peeledEdge reports whether pred is a loop's peeled iteration's back edge
// to its header h: a block that polls at h's state and goes there.
func peeledEdge(pred, h *Block) bool {
	return len(pred.Succs) == 1 && pred.Succs[0] == h && len(pred.Values) == 1 && pred.Values[0].Op == OpPoll &&
		pred.Values[0].State != nil && h.Header != nil && pred.Values[0].State.PC == h.Header.PC
}

// peelSources are loops of the shapes peeling meets: of zero, one or many
// turns, with a continue (two back edges), a break and a return in the
// body, a labelled continue to an outer loop, in a nest, a do-while, and a
// guard of an invariant -- an array read, an unboxing -- that the first
// turn's values may fail.
var peelSources = []string{
	`function f(x, y, a, n) { var s = 0; for (var i = 0; i < n; i++) { s += x[i] * a } return s }`,
	`function f(x, y, a, n) { for (var i = 0; i < n; i++) { y[i] = x[i] * a } return n }`,
	`function f(x, y, a, n) { var s = 0; for (var i = 0; i < n; i++) { if (x[i] > a) continue; s += x[i] } return s }`,
	`function f(x, y, a, n) { var s = 0; for (var i = 0; i < n; i++) { if (x[i] === a) break; s += y[i] } return s }`,
	`function f(x, y, a, n) { for (var i = 0; i < n; i++) { if (x[i] === a) return i; } return -1 }`,
	`function f(x, y, a, n) { var s = 0; outer: for (var j = 0; j < n; j++) { for (var i = 0; i < n; i++) { if (i > a) continue outer; s += x[i] * y[j] } } return s }`,
	`function f(x, y, a, n) { var s = 0, i = 0; do { s += x[i] + a; i++ } while (i < n); return s }`,
	`function f(x, y, a, n) { var s = 0; while (n > 0) { s = s * a + y.length; n-- } return s }`,
	`function f(x, y, a, n) { var s = 0; for (var i = 0; i < n; i++) { for (var j = 0; j < n; j++) s += x[j] } for (var k = 0; k < n; k++) s -= y[k] * a; return s }`,
}

// Each peeled loop does what the slot IR does from every entry, its
// peeled iteration's exits among them, polls at every back edge and every
// few, the peeled one's too, and in code compiled for each loop.
func TestPeeledMatchesSlotIR(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6))
	for _, src := range peelSources {
		p := lowerRegProgram(t, src)
		builds := append([]*Func{}, osrBuilds(t, p, nil)...)
		f, err := Build(p)
		if err != nil {
			t.Fatal(err)
		}
		builds = append(builds, f)
		peeled, finished := 0, 0
		for _, f := range builds {
			peeled += f.Peel.Loops
			Optimize(f)
			if err := Check(f); err != nil {
				t.Fatalf("%s: %v\n%s", src, err, f)
			}
			for _, e := range f.Entries {
				for trial := 0; trial < 40; trial++ {
					slots := make([]ir.Value, p.Locals+p.StackSize)
					for i := range slots {
						slots[i] = randomValue(r)
					}
					// x and y arrays, or not, a a number or not, n a few.
					base := p.ParamBase
					slots[base] = ir.Value{Kind: ir.Opaque, Bits: uint64(r.IntN(4))}
					slots[base+1] = ir.Value{Kind: ir.Opaque, Bits: uint64(r.IntN(4))}
					if r.IntN(8) == 0 {
						slots[base] = randomValue(r)
					}
					if r.IntN(3) != 0 {
						slots[base+2] = ir.Float(float64(r.IntN(5) - 1))
					}
					slots[base+3] = ir.Float(float64(r.IntN(6)))
					heap := randomHeap(r)
					for _, poll := range []int{0, 1, 3} {
						if compare(t, p, f, e.PC, slots, poll, heap) {
							finished++
						}
					}
				}
			}
		}
		if peeled == 0 {
			t.Errorf("%s: no loop peeled", src)
		}
		if finished == 0 {
			t.Errorf("%s: no run finished", src)
		}
	}
}

// loopsOf is each loop header of f's blocks, with the blocks of its
// natural loop: those that reach one of its back edges without passing it.
func loopsOf(f *Func) map[*Block]map[*Block]bool {
	loops := map[*Block]map[*Block]bool{}
	for _, h := range f.Blocks {
		if !h.LoopHeader {
			continue
		}
		in := map[*Block]bool{h: true}
		var work []*Block
		for i, p := range h.Preds {
			if h.Backedge[i] && !in[p] {
				in[p] = true
				work = append(work, p)
			}
		}
		for len(work) != 0 {
			b := work[len(work)-1]
			work = work[:len(work)-1]
			for _, p := range b.Preds {
				if !in[p] {
					in[p] = true
					work = append(work, p)
				}
			}
		}
		loops[h] = in
	}
	return loops
}

// invariantGuards are f's guards of one operand in a loop whose operand is
// defined outside it, by op's name.
func invariantGuards(f *Func) map[string]int {
	out := map[string]int{}
	for _, in := range loopsOf(f) {
		for b := range in {
			for _, v := range b.Values {
				if v.Op.isGuard() && !v.Op.readsMemory() && len(v.Args) == 1 && !in[v.Args[0].Block] {
					out[v.Op.String()]++
				}
			}
		}
	}
	return out
}

// The guards of the loop's invariants -- an array's indexedof, a number's
// unboxing -- are made in its peeled iteration alone: the loop's body has
// the peeled ones, which dominate it (Optimize's repeated). NavierStokes'
// lin_solve's inner loop had indexedof x0 and unbox a at every turn,
// Crypto's am3 its two arrays' indexedof, in its code for the loop too.
func TestPeelGuardsLeaveTheLoop(t *testing.T) {
	for _, src := range []string{
		`function lin_solve(x, x0, a, c, width, j, n) {
			var invC = 1 / c, lastRow = (j - 1) * width, currentRow = j * width, nextRow = (j + 1) * width
			var lastX = x[currentRow]
			++currentRow
			for (var i = 1; i <= n; i++)
				x[currentRow] = lastX = (x0[currentRow] + a * (lastX + x[++currentRow] + x[++lastRow] + x[++nextRow])) * invC
		}`,
		`function am3(ta, i, x, wa, j, c, n) {
			var xl = x & 0x3fff, xh = x >> 14
			while (--n >= 0) {
				var l = ta[i] & 0x3fff
				var h = ta[i++] >> 14
				var m = xh * l + h * xl
				l = xl * l + ((m & 0x3fff) << 14) + wa[j] + c
				c = (l >> 28) + (m >> 14) + xh * h
				wa[j++] = l & 0xfffffff
			}
			return c
		}`,
	} {
		p := lowerRegProgram(t, src)
		builds := osrBuilds(t, p, nil)
		f, err := Build(p)
		if err != nil {
			t.Fatal(err)
		}
		builds = append(builds, f)
		for _, f := range builds {
			before := invariantGuards(lowered(t, p, f.FrameAt))
			Optimize(f)
			if f.Peel.Loops != 1 {
				t.Fatalf("%d loops peeled, want 1:\n%s", f.Peel.Loops, f)
			}
			if after := invariantGuards(f); len(after) != 0 || before["indexedof"] == 0 {
				t.Errorf("code at r%d: guards of invariants in the loop %v, unpeeled %v:\n%s", f.FrameAt, after, before, f)
			}
		}
	}
}

// A loop planned peeled is built peeled only where a guard of an
// invariant is on its every turn for the peeled iteration to take out
// (decidePeel): an array's indexedof in the first, whose loop then runs
// without it. The second's turn is arithmetic of invariants, no guard of
// any: its copy is dropped, and it is built as a build that peels no loop
// builds it, LICM hoisting the invariants as there.
func TestPeelOnlyWhereAGuardLeaves(t *testing.T) {
	t.Parallel()
	p := lowerRegProgram(t, `function f(x, a, n) { var s = 0; for (var i = 0; i < n; i++) s += x[i]; return s }`)
	f, err := Build(p)
	if err != nil {
		t.Fatal(err)
	}
	Optimize(f)
	if f.Peel.Loops != 1 || f.Peel.Unguarded != 0 || len(invariantGuards(f)) != 0 {
		t.Errorf("x[i]: %+v, guards of invariants in the loop %v:\n%s", f.Peel, invariantGuards(f), f)
	}
	p = lowerRegProgram(t, `function f(a, n) { a = a | 0; n = n | 0; var s = 0; for (var i = 0; i < n; i = i + 1 | 0) s = s + (a * 3 + 7 | 0) | 0; return s }`)
	f, err = Build(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := Check(f); err != nil {
		t.Fatal(err)
	}
	none, err := BuildIn(&Workspace{Peel: PeelNone}, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	Optimize(f)
	Optimize(none)
	if f.Peel != (PeelCounts{Unguarded: 1}) {
		t.Errorf("arithmetic: %+v, want the loop's copy dropped:\n%s", f.Peel, f)
	}
	if f.Hoisted == 0 || f.Hoisted != none.Hoisted || len(f.Blocks) != len(none.Blocks) {
		t.Errorf("arithmetic: %d hoisted in %d blocks, %d in %d with no loop peeled:\n%s\n%s", f.Hoisted, len(f.Blocks), none.Hoisted, len(none.Blocks), f, none)
	}
}

// peelMadeFeedback has every object literal made from a pool, and every
// property's operation met one shape, found where site says.
type peelMadeFeedback struct {
	knowsNothing
	site PropertySite
}

func (f *peelMadeFeedback) Literal(int) (LiteralSite, bool)         { return LiteralSite{Pool: 0x1000}, true }
func (f *peelMadeFeedback) Define(int) (*PropertyAdd, bool)         { return nil, false }
func (f *peelMadeFeedback) Property(int) (PropertySite, bool)       { return f.site, true }
func (f *peelMadeFeedback) StringProperty(int) (PropertySite, bool) { return PropertySite{}, false }

// A loop's guard of an object made before the loop is no reason to peel
// it: the object's allocation answers it. A guard of what is loaded of
// such an object is one: its allocation says nothing of the value's kind,
// and the copy takes the guard out -- unless the same guard is made before
// the loop on every way to it, past a join too, or the load is of a
// prototype's cell and the object is left unmade, where the load and its
// guard stay in the loop, peeled or not.
func TestPeelGuardOfAMadeObject(t *testing.T) {
	t.Parallel()
	own := PropertySite{Shape: 0x10000, Index: 1}
	inherited := PropertySite{Shape: 0x10000, Index: 1, Holders: [2]Holder{{Object: 0x20000, Shape: 0x30000}}}
	for _, c := range []struct {
		name, src string
		site      PropertySite
		peeled    bool
	}{
		{"the object itself", `function f(x, n) { var o = {}, s = 0; for (var i = 0; i < n; i++) s += o.a; return s }`, own, false},
		{"its property's value", `function f(x, n) { var o = {}, s = 0; for (var i = 0; i < n; i++) s += o.a[i]; return s }`, own, true},
		{"its property's value, guarded before a join", `function f(x, n) { var o = {}, s = o.a[0]; if (n > 5) s += 1; for (var i = 0; i < n; i++) s += o.a[i]; return s }`, own, false},
		{"its property's value, guarded on one way", `function f(x, n) { var o = {}, s = 0; if (n > 5) s += o.a[0]; for (var i = 0; i < n; i++) s += o.a[i]; return s }`, own, true},
		{"a prototype's property's value", `function f(x, n) { var o = {}, s = 0; for (var i = 0; i < n; i++) s += o.a[i]; return s }`, inherited, false},
		{"a prototype's property's value, the object stored", `function f(x, n) { var o = {}, s = 0; x[0] = o; for (var i = 0; i < n; i++) s += o.a[i]; return s }`, inherited, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			p := lowerRegProgram(t, c.src)
			built := map[PeelMode]*Func{}
			for _, mode := range []PeelMode{PeelPlanned, PeelNone, PeelAll} {
				f, err := BuildIn(&Workspace{Peel: mode}, p, &peelMadeFeedback{site: c.site})
				if err != nil {
					t.Fatal(err)
				}
				if err := Check(f); err != nil {
					t.Fatal(err)
				}
				Optimize(f)
				built[mode] = f
			}
			if got := built[PeelPlanned].Peel; (got.Loops == 1) != c.peeled || got.Loops+got.Unguarded != 1 {
				t.Errorf("%+v, want the loop peeled %v:\n%s", got, c.peeled, built[PeelPlanned])
			}
			// The copy takes the guard of the value loaded (indexedof) out of
			// the loop, of one block, where it is peeled for it.
			guards := func(mode PeelMode) (n int) {
				for _, b := range built[mode].Blocks {
					for _, v := range b.Values {
						if b.LoopHeader && v.Op == OpIndexedOf {
							n++
						}
					}
				}
				return n
			}
			if none, all := guards(PeelNone), guards(PeelAll); c.peeled && (none != 1 || all != 0) {
				t.Errorf("the value's guard is in the loop %d times not peeled and %d peeled, want 1 and 0:\n%s\n%s", none, all, built[PeelNone], built[PeelAll])
			}
		})
	}
}

// A loop is not peeled for a guard that a guard before it repeats, in a
// block every way to the loop comes through, joins between or none:
// Optimize merges the loop's with that one either way. A guard made on one
// way to the loop alone is no such guard. Each loop is built not peeled and peeled, and
// the guards of invariants the first has and the second has not
// (PeelGuards) are what the builder's choice is held to.
func TestPeelGuardBeforeAJoin(t *testing.T) {
	t.Parallel()
	own := PropertySite{Shape: 0x10000, Index: 1}
	for _, c := range []struct {
		name, src string
		loops     int
		peeled    bool
	}{
		{"no guard before", `function f(x, n) { var s = 0; for (var i = 0; i < n; i++) s += x[i]; return s }`, 1, true},
		{"past a join", `function f(x, n) { var s = x[0]; if (n > 5) s += 1; for (var i = 0; i < n; i++) s += x[i]; return s }`, 1, false},
		{"past three joins", `function f(x, n) { var s = x[0]; if (n > 5) s += 1; if (n > 6) { if (n > 7) s += 2; s += 3 } for (var i = 0; i < n; i++) s += x[i]; return s }`, 1, false},
		{"on one way", `function f(x, n) { var s = 0; if (n > 5) s += x[0]; for (var i = 0; i < n; i++) s += x[i]; return s }`, 1, true},
		{"in the body of a loop around it", `function f(x, n) { var s = 0; for (; n > 0; n--) { s += x[0]; if (n > 5) for (var j = 0; j < n; j++) s += j; for (var i = 0; i < n; i++) s += x[i] } return s }`, 2, false},
		{"on one way in a loop around it", `function f(x, n) { var s = 0; for (; n > 0; n--) { if (n > 5) { s += x[0]; for (var j = 0; j < n; j++) s += j } for (var i = 0; i < n; i++) s += x[i] } return s }`, 2, true},
		{"a shape's check past a join", `function f(o, n) { var s = o.a; if (n > 5) s += 1; for (var i = 0; i < n; i++) s += o.a; return s }`, 1, false},
		{"a shape's check on one way", `function f(o, n) { var s = 0; if (n > 5) s += o.a; for (var i = 0; i < n; i++) s += o.a; return s }`, 1, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			p := lowerRegProgram(t, c.src)
			built := map[PeelMode]*Func{}
			type loopGuard struct {
				loop  PeelLoop
				guard PeelGuard
			}
			guards := map[PeelMode]map[loopGuard]int{}
			for _, mode := range []PeelMode{PeelPlanned, PeelNone, PeelAll} {
				f, err := BuildIn(&Workspace{Peel: mode}, p, &peelMadeFeedback{site: own})
				if err != nil {
					t.Fatal(err)
				}
				if err := Check(f); err != nil {
					t.Fatal(err)
				}
				Optimize(f)
				built[mode] = f
				guards[mode] = map[loopGuard]int{}
				for _, g := range f.PeelGuards() {
					guards[mode][loopGuard{g.Loop, g.Guard}] += g.N
				}
			}
			if got := built[PeelPlanned].Peel; (got.Loops == 1) != c.peeled || got.Loops+got.Unguarded != c.loops {
				t.Errorf("%+v, want the last loop alone peeled %v:\n%s", got, c.peeled, built[PeelPlanned])
			}
			leaves := false
			for g, n := range guards[PeelNone] {
				leaves = leaves || n > guards[PeelAll][g]
			}
			if leaves != c.peeled {
				t.Errorf("guards of invariants in the loop not peeled %v, peeled %v; want some to leave %v:\n%s\n%s", guards[PeelNone], guards[PeelAll], c.peeled, built[PeelNone], built[PeelAll])
			}
		})
	}
}

// lowered is p built at frame (BuildInAt) and optimized with no loop
// peeled: without the register code's sizes (ir.Program's Bytes), which
// peeling bounds a loop by.
func lowered(t *testing.T, p *ir.Program, frame int) *Func {
	t.Helper()
	q := *p
	q.Bytes = nil
	f, err := BuildInAt(new(Workspace), &q, nil, frame)
	if err != nil {
		t.Fatal(err)
	}
	Optimize(f)
	return f
}

// Which loops are peeled: TurboFan's leaf loops, a loop with no loop
// inside it, not resumable, not its back edge alone, of fewer than
// peelSize bytes, with no total for the compile (peelable); each loop not
// peeled is counted by why. Peeling refuses nothing: every one of these is
// built.
func TestPeelChoice(t *testing.T) {
	body := func(n int) string { return strings.Repeat(`s += x[i] * a; `, n) }
	for _, c := range []struct {
		src  string
		want PeelCounts
	}{
		{`function f(x, a, n) { var s = 0; for (var i = 0; i < n; i++) s += x[i]; return s }`,
			PeelCounts{Loops: 1}},
		{`function f(x, a, n) { var s = 0; for (var j = 0; j < n; j++) for (var i = 0; i < n; i++) s += x[i]; return s }`,
			PeelCounts{Loops: 1, Inner: 1}},
		{`function* f(x, a, n) { for (var i = 0; i < n; i++) yield x[i] }`,
			PeelCounts{Resumable: 1}},
		{`function f(x, a, n) { if (n) for (;;) {} return 1 }`,
			PeelCounts{Empty: 1}},
		// 920 bytes, past the bound.
		{`function f(x, a, n) { var s = 0; for (var i = 0; i < n; i++) { ` + body(60) + `} return s }`,
			PeelCounts{Large: 1}},
		// Three of 650 bytes, 1,950 together, more than Maglev's total
		// of 900, each peeled: no total bounds a compile's.
		{`function f(x, a, n) { var s = 0; for (var i = 0; i < n; i++) { ` + body(42) + `} for (var i = 0; i < n; i++) { ` + body(42) + `} for (var i = 0; i < n; i++) { ` + body(42) + `} return s }`,
			PeelCounts{Loops: 3}},
	} {
		p := lowerRegProgram(t, c.src)
		f, err := Build(p)
		if err != nil {
			t.Fatalf("%s: %v", c.src, err)
		}
		got := f.Peel
		got.Bytes = 0
		if got != c.want {
			t.Errorf("%s: %+v, want %+v (%d bytes)", c.src, f.Peel, c.want, f.Peel.Bytes)
		}
		if f.Peel.Loops != 0 && (f.Peel.Bytes <= 0 || f.Peel.Bytes >= 3*peelSize) {
			t.Errorf("%s: %d bytes peeled", c.src, f.Peel.Bytes)
		}
	}
}

// A peeled loop's header is reached by its back edges and its peeled
// iteration's alone, each through a block that polls at the header's
// state; what came into the loop comes into the peeled iteration, whose
// blocks are the loop's over again, at the same instructions, and of no
// loop: its edges into the loop's header are no back edges.
func TestPeelShape(t *testing.T) {
	src := `function f(x, a, n) { var s = 0; for (var i = 0; i < n; i++) { if (x[i] > a) continue; s += x[i] } return s }`
	p := lowerRegProgram(t, src)
	f, err := Build(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := Check(f); err != nil {
		t.Fatal(err)
	}
	var header *Block
	for _, b := range f.Blocks {
		if b.LoopHeader {
			if header != nil {
				t.Fatalf("two loops:\n%s", f)
			}
			header = b
		}
	}
	if header == nil {
		t.Fatalf("no loop:\n%s", f)
	}
	back, peeled := 0, 0
	for i, pr := range header.Preds {
		switch {
		case header.Backedge[i]:
			back++
		case peeledEdge(pr, header):
			peeled++
		default:
			t.Errorf("the header b%d is reached from b%d, neither:\n%s", header.ID, pr.ID, f)
		}
	}
	// The step's: the continue goes to the step, as register code's loops
	// have one back edge.
	if back != 1 || peeled != 1 {
		t.Errorf("%d back edges and %d of the peeled iteration's, want 1 and 1:\n%s", back, peeled, f)
	}
	at := map[int]int{}
	for _, b := range f.Blocks {
		if b.PC >= header.PC && b.PC >= 0 {
			at[b.PC]++
		}
	}
	if at[header.PC] != 3 {
		// The header, its copy and the poll.
		t.Errorf("%d blocks at the header's PC, want 3:\n%s", at[header.PC], f)
	}
}

type peelLiteralFeedback struct {
	knowsNothing
	asked int
}

func (f *peelLiteralFeedback) Literal(int) (LiteralSite, bool) {
	f.asked++
	return LiteralSite{Pool: 1}, true
}

func (f *peelLiteralFeedback) Define(int) (*PropertyAdd, bool) { return nil, false }

// A peeled callee's copy and the frame it copies, once that has literals,
// share them: a literal either asks for after the copy is made is one keep
// cell in both, whichever asks first and whatever the other asked since.
// Kept as two lists over one arena's spare room, each frame's next literal
// had overwritten the other's, which then asked again for a second cell.
func TestPeelSharesLiterals(t *testing.T) {
	t.Parallel()
	for _, arena := range []bool{false, true} {
		fb := &peelLiteralFeedback{}
		p := &ir.Program{Code: []ir.Instruction{{Op: ir.Nop}, {Op: ir.Nop}, {Op: ir.Nop}, {Op: ir.Nop}}}
		f := &Func{}
		if arena {
			f.ws = &Workspace{}
			f.ws.init()
		}
		fr := &frame{p: p, fb: fb}
		b := builder{f: f}
		ask := func(x *frame, pc int) int {
			b.enter(x)
			_, k, ok := b.literal(pc)
			if !ok {
				t.Fatalf("arena %v: the literal at %d has no cell", arena, pc)
			}
			return k
		}
		first := ask(fr, 0)
		cp := b.cloneOne(fr, nil)
		cp2 := b.cloneOne(cp, nil)
		inCopy := ask(cp, 1)
		inFrame := ask(fr, 2)
		inCopy2 := ask(cp2, 3)
		for _, x := range []*frame{fr, cp, cp2} {
			for pc, want := range []int{first, inCopy, inFrame, inCopy2} {
				if k := ask(x, pc); k != want {
					t.Errorf("arena %v: the literal at %d has cell %d, want %d", arena, pc, k, want)
				}
			}
		}
		if fb.asked != 4 || f.Keeps != 4 {
			t.Errorf("arena %v: literals asked %d times for %d cells, want 4 and 4", arena, fb.asked, f.Keeps)
		}
		if arena {
			f.ws.Rewind()
		}
	}
}

// TestPeelReadAgain holds what a loop's guard is said to repeat before the
// loop to a guard of the same value: a binding read twice is, one written
// or another's between or besides is not.
func TestPeelReadAgain(t *testing.T) {
	t.Parallel()
	read := func(b *Block, index int) *Value {
		c := &Value{Op: OpUpvalueCell, Index: index, Block: b}
		v := &Value{Op: OpLoadCell, Args: []*Value{c}, Block: b}
		b.Values = append(b.Values, c, v)
		return v
	}
	write := func(b *Block) {
		b.Values = append(b.Values, &Value{Op: OpPropWrite, Upvalue: true, Block: b})
	}
	for _, c := range []struct {
		name   string
		second int
		apart  bool
		before func(b *Block)
		join   bool
		want   bool
	}{
		{name: "twice", want: true},
		{name: "twice, a block apart", apart: true, want: true},
		{name: "another binding's", second: 1},
		{name: "written between", before: write},
		{name: "written between, a block apart", apart: true, before: write},
		{name: "past a join", apart: true, join: true},
	} {
		first := &Block{}
		x := read(first, 0)
		if c.before != nil {
			c.before(first)
		}
		last := first
		if c.apart {
			last = &Block{Preds: []*Block{first}}
			if c.join {
				last.Preds = append(last.Preds, first)
			}
		}
		y := read(last, c.second)
		write(last) // after both: it takes nothing back
		q := &peelInvariant{}
		if got := q.readAgain(x, y); got != c.want {
			t.Errorf("%s: read again %v, want %v", c.name, got, c.want)
		}
	}
}
