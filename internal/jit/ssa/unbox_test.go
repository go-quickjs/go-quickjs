package ssa

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/compiler"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ir"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// compiledFunctionForTest is the first function src declares, compiled.
func compiledFunctionForTest(t *testing.T, src string) *bytecode.Function {
	t.Helper()
	prog, err := parser.Parse(src, parser.Options{})
	if err != nil {
		t.Fatal(err)
	}
	top, err := compiler.Compile(prog, compiler.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range top.Constants {
		if c.Kind == bytecode.ConstFunction {
			return c.Fn
		}
	}
	t.Fatal("no function")
	return nil
}

// paramSlot is the slot of a register program's first parameter: its
// registers 0 and 1 are the function and its this (ir.Program's
// ParamBase).
const paramSlot = 2

func lowerJS(t *testing.T, src string) *Func {
	t.Helper()
	prog, err := parser.Parse(src, parser.Options{})
	if err != nil {
		t.Fatal(err)
	}
	top, err := compiler.Compile(prog, compiler.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range top.Constants {
		if c.Kind == bytecode.ConstFunction {
			p, err := jitcompile.LowerReg(c.Fn.RegCode(), c.Fn)
			if err != nil {
				t.Fatal(err)
			}
			f, err := Build(p)
			if err != nil {
				t.Fatal(err)
			}
			return f
		}
	}
	t.Fatal("no function")
	return nil
}

// A numeric loop's variables stay unboxed: its phis are Float64, and the only
// tag checks left are at entries, where a slot first comes in.
func TestOptimizeKeepsLoopsUnboxed(t *testing.T) {
	f := lowerJS(t, `function sum(n){let s=0;for(let i=0;i<n;i++)s+=i;return s}`)
	Optimize(f)
	if err := Check(f); err != nil {
		t.Fatal(err)
	}
	tagged, float := 0, 0
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op == OpPhi && v.Type == Tagged {
				tagged++
			}
			if v.Op == OpPhi && v.Type == Float64 {
				float++
			}
			if v.Op == OpUnboxF64 && b.PC >= 0 && b.LoopHeader {
				t.Errorf("a tag check in the loop header b%d: %v", b.ID, v)
			}
		}
	}
	if tagged != 0 || float < 2 {
		t.Fatalf("%d tagged and %d float phis, want 0 and at least 2:\n%s", tagged, float, f)
	}
}

// An entry loads only the locals the interpreter may read from there before
// it writes them, as frame states name only those: the loop's entry, at its
// header, loads n, s and i, not b, which is written after the loop first.
// What runs from each entry is still the slot IR's (TestBuildMatchesSlotIR).
func TestEntriesLoadLiveLocals(t *testing.T) {
	fn := compiledFunctionForTest(t, `function f(n){let s=0;for(let i=0;i<n;i++)s=(s+i)|0;let b=s+1;return b}`)
	p, err := jitcompile.LowerReg(fn.RegCode(), fn)
	if err != nil {
		t.Fatal(err)
	}
	f, err := Build(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := Check(f); err != nil {
		t.Fatal(err)
	}
	// b's register: the one the function returns (ret), as the register
	// code keeps no map of its locals (RegCode's LocalReg) where nothing
	// reads one by it.
	b := -1
	for _, w := range fn.RegCode().Code {
		if w.Op() == bytecode.RRet {
			b = int(w.A())
		}
	}
	if b < 0 {
		t.Fatal("no return of b")
	}
	// The function's code, entered at its start, and the code for
	// on-stack replacement at the loop's header, entered there.
	fs := append([]*Func{f}, osrBuilds(t, p, nil)...)
	loops := 0
	for _, f := range fs {
		for _, e := range f.Entries {
			if e.PC != 0 {
				loops++
			}
			for _, v := range e.Block.Values {
				if v.Op == OpLoadSlot && v.Aux < p.Live.N && !p.LiveAt(e.PC, v.Aux) {
					t.Errorf("the entry at pc %d loads local %d, dead there:\n%s", e.PC, v.Aux, f)
				}
				if v.Op == OpLoadSlot && e.PC != 0 && v.Aux == b {
					t.Errorf("the loop's entry at pc %d loads b:\n%s", e.PC, f)
				}
			}
		}
	}
	if loops == 0 {
		t.Fatalf("no entry at the loop's header:\n%s", f)
	}
}

// sitesFeedback knows every property site, by key alone.
type sitesFeedback struct{}

func (sitesFeedback) Property(int) (PropertySite, bool) { return PropertySite{Key: 1}, true }
func (sitesFeedback) Global(int) (GlobalSite, bool)     { return GlobalSite{}, false }
func (sitesFeedback) Generic(int) bool                  { return false }
func (sitesFeedback) EntryGeneric(int) bool             { return false }
func (sitesFeedback) Inline(int) (InlineSite, bool)     { return InlineSite{}, false }
func (sitesFeedback) NativeCalls(int) []CallSite        { return nil }

// A function's code has an entry at its start and, once Go has
// gone on there (ResumeFeedback), after what Go is sure to run -- a call,
// an instruction left to it whole -- but not after a property read it
// makes natively, whose guard's exit the interpreter goes on from to the
// loop's header, as from V8's deoptimizations. A read left to Go whole has
// one. Where Go has not gone on, none has one: an entry merges every value
// live there with its loads, which loses what the code knows of them. Its
// loop's header has none: the code for on-stack replacement there has
// one, and none at the start, which no path from the header reaches.
func TestEntriesAfterGuards(t *testing.T) {
	fn := compiledFunctionForTest(t, `function f(o,n){let s=0;for(let i=0;i<n;i++){s=(s+o.x)|0;g()}return s}`)
	p, err := jitcompile.LowerReg(fn.RegCode(), fn)
	if err != nil {
		t.Fatal(err)
	}
	entries := func(fb Feedback, osr int) map[int]bool {
		f, err := BuildInAt(new(Workspace), p, fb, osr)
		if err != nil {
			t.Fatal(err)
		}
		if err := Check(f); err != nil {
			t.Fatal(err)
		}
		at := map[int]bool{}
		for _, e := range f.Entries {
			at[e.PC] = true
		}
		return at
	}
	var read, call, header int = -1, -1, -1
	for pc, in := range p.Code {
		switch {
		case in.Op == ir.PropertyRead:
			read = pc
		case in.Op == ir.Host:
			call = pc
		case (in.Op == ir.Jump || in.Op == ir.Branch) && in.Target <= pc:
			header = in.Target
		}
	}
	if read < 0 || call < 0 || header < 0 {
		t.Fatalf("read %d, call %d, header %d", read, call, header)
	}
	for _, c := range []struct {
		fb, resumed Feedback
		read        bool
	}{{sitesFeedback{}, resumedSitesFeedback{}, false}, {nil, resumedFeedback{}, true}} {
		osr := int(p.Maps[header].PC)
		if at := entries(c.fb, 0); !at[0] || at[header] || at[call+1] || at[read+1] {
			t.Errorf("feedback %#v: entries %v; want 0, none at %d, %d or %d before Go went on there", c.fb, at, header, call+1, read+1)
		}
		if at := entries(c.fb, osr); at[0] || !at[header] || at[call+1] || at[read+1] {
			t.Errorf("feedback %#v: OSR entries %v; want %d, none at 0, %d or %d", c.fb, at, header, call+1, read+1)
		}
		at := entries(c.resumed, 0)
		if !at[0] || at[header] || !at[call+1] || at[read+1] != c.read {
			t.Errorf("feedback %#v: entries %v; want 0, %d and, %v, %d, none at %d", c.resumed, at, call+1, c.read, read+1, header)
		}
		at = entries(c.resumed, osr)
		if at[0] || !at[header] || !at[call+1] || at[read+1] != c.read {
			t.Errorf("feedback %#v: OSR entries %v; want %d, %d and, %v, %d, none at 0", c.resumed, at, header, call+1, c.read, read+1)
		}
	}
}

// resumedSitesFeedback is sitesFeedback where Go has gone on after every
// instruction (ResumeFeedback).
type resumedSitesFeedback struct{ sitesFeedback }

func (resumedSitesFeedback) Resumed(int) bool { return true }

// siteFeedback knows every property site as site.
type siteFeedback struct{ site PropertySite }

func (s siteFeedback) Property(int) (PropertySite, bool) { return s.site, true }
func (siteFeedback) Global(int) (GlobalSite, bool)       { return GlobalSite{}, false }
func (siteFeedback) Generic(int) bool                    { return false }
func (siteFeedback) EntryGeneric(int) bool               { return false }
func (siteFeedback) Inline(int) (InlineSite, bool)       { return InlineSite{}, false }
func (siteFeedback) NativeCalls(int) []CallSite          { return nil }

// A property read that meets a receiver its site was not compiled for
// deoptimizes (ir.GuardExit), as V8's map checks do, the interpreter making
// it and its cache learning the shape; but at a megamorphic site, which
// leaves for Go (ir.HostExit) what it does not find further. A site that
// knows no shape at all deoptimizes at every read, as V8's code does for
// insufficient feedback: its block ends there, with no read made and no
// entry after it. None has an entry after it.
func TestBuildPropertyMissesDeoptimize(t *testing.T) {
	fn := compiledFunctionForTest(t, `function f(o,n){let s=0;for(let i=0;i<n;i++){s=(s+o.x)|0}return s}`)
	p, err := jitcompile.LowerReg(fn.RegCode(), fn)
	if err != nil {
		t.Fatal(err)
	}
	read := -1
	for pc, in := range p.Code {
		if in.Op == ir.PropertyRead {
			read = pc
		}
	}
	if read < 0 {
		t.Fatal("no read")
	}
	// A state's PC is the read's register pc (ir.Program's Origin), and
	// what follows it starts the next register instruction's lowering.
	readPC, after := int(p.Origin[read]), p.At(p.Origin[read]+1)
	for _, c := range []struct {
		site PropertySite
		kind ir.ExitKind
		made bool
	}{
		{PropertySite{Key: 1}, ir.GuardExit, false},
		{PropertySite{Key: 1, Shape: 0x1000}, ir.GuardExit, true},
		{PropertySite{Key: 1, Shape: 0x1000, Megamorphic: true}, ir.HostExit, true},
		{PropertySite{Key: 1, Megamorphic: true}, ir.HostExit, true},
		// An empty cache's read, which may have run where nothing filled
		// it: made natively, by its receiver's own table (Scan).
		{PropertySite{Key: 1, Scan: true}, ir.GuardExit, true},
	} {
		f, err := BuildWith(p, siteFeedback{c.site})
		if err != nil {
			t.Fatal(err)
		}
		if err := Check(f); err != nil {
			t.Fatal(err)
		}
		made, ended := false, false
		for _, b := range f.Blocks {
			for _, v := range b.Values {
				if v.Op == OpPropRead {
					made = true
					if ir.ExitKind(v.Aux) != c.kind {
						t.Errorf("%+v: the read exits as %v, want %v", c.site, ir.ExitKind(v.Aux), c.kind)
					}
				}
			}
			if b.Kind == BlockExit && b.State != nil && int(b.State.PC) == readPC {
				ended = true
				if b.ExitKind != c.kind {
					t.Errorf("%+v: the read's block exits as %v, want %v", c.site, b.ExitKind, c.kind)
				}
			}
		}
		if made != c.made || !c.made && !ended {
			t.Errorf("%+v: read made natively %v, its block ended %v at %d:\n%s", c.site, made, ended, read, f)
		}
		for _, e := range f.Entries {
			if e.PC == read+1 || e.PC == after {
				t.Errorf("%+v: an entry after the read", c.site)
			}
		}
	}
}

// Build leaves the phis' shadows and the stores' checks to Optimize, which
// would make them again for what it keeps; Finish makes them, once, for
// whatever runs or compiles a Func Optimize has not.
func TestShadowsMadeOnce(t *testing.T) {
	const src = `function f(a,b,c){let t=c?a:b;return t}`
	shadows := func(f *Func) (n int) {
		for _, b := range f.Blocks {
			for _, v := range b.Values {
				if v.Op == OpPhi && v.Type == Source {
					n++
				}
			}
		}
		return n
	}
	f := lowerJS(t, src)
	if n := shadows(f); n != 0 {
		t.Fatalf("Build made %d shadows:\n%s", n, f)
	}
	f.Finish()
	n := shadows(f)
	if err := Check(f); n == 0 || err != nil {
		t.Fatalf("Finish made %d shadows (%v):\n%s", n, err, f)
	}
	f.Finish()
	if again := shadows(f); again != n {
		t.Fatalf("a second Finish made %d shadows, not %d:\n%s", again, n, f)
	}
	g := lowerJS(t, src)
	Optimize(g)
	Optimize(f)
	if err := Check(g); shadows(g) == 0 || shadows(f) != shadows(g) || err != nil {
		t.Fatalf("Optimize made %d shadows alone, %d after Finish (%v):\n%s", shadows(g), shadows(f), err, g)
	}
}

// Optimize unboxes phis at the start of a round, so that the boxes it
// makes cancel in the same round's walk: a function is mostly done in two
// rounds, the second finding nothing, not three. A loop of register code
// tests at its foot, and the number it carries out meets the way around
// it in a phi whose box the loop header's phi uses too: unboxed in the
// same round as the header's (unboxPhis' merged). The corpus takes 24
// rounds.
func TestOptimizeRounds(t *testing.T) {
	rounds := 0
	for _, src := range jsCorpus {
		f := lowerJS(t, src)
		Optimize(f)
		rounds += f.rounds
	}
	if rounds > 2*len(jsCorpus)+2 {
		t.Errorf("%d rounds for %d functions", rounds, len(jsCorpus))
	}
}

// goCallsFeedback has every call made by a call of Go (GoCall), which
// native code goes on after.
type goCallsFeedback struct{}

func (goCallsFeedback) Property(int) (PropertySite, bool) { return PropertySite{}, false }
func (goCallsFeedback) Global(int) (GlobalSite, bool)     { return GlobalSite{}, false }
func (goCallsFeedback) Generic(int) bool                  { return false }
func (goCallsFeedback) EntryGeneric(int) bool             { return false }
func (goCallsFeedback) Inline(int) (InlineSite, bool)     { return InlineSite{}, false }
func (goCallsFeedback) NativeCalls(int) []CallSite {
	return []CallSite{{Go: GoCall, ThisSlot: -1}}
}
func (goCallsFeedback) GoCalls() bool { return true }

// A captured binding is loaded from its cell where it is read, not after
// every call that may have assigned it: a function reading each of a
// hundred bindings between a hundred calls loads each once, where loading
// them all after each call made ten thousand loads -- RegExp's run blocks,
// of hundreds of bindings and a thousand calls each, took a hundred
// megabytes to compile.
func TestBuildLoadsCapturedBindingsWhereRead(t *testing.T) {
	var src strings.Builder
	src.WriteString("function outer(){var ")
	for i := range 100 {
		if i > 0 {
			src.WriteString(",")
		}
		fmt.Fprintf(&src, "a%d=%d", i, i)
	}
	src.WriteString(";return function f(g){var s=0;")
	for i := range 100 {
		fmt.Fprintf(&src, "g();s+=a%d;", i)
	}
	src.WriteString("return s}}")
	outer := compiledFunctionForTest(t, src.String())
	var fn *bytecode.Function
	for _, c := range outer.Constants {
		if c.Kind == bytecode.ConstFunction {
			fn = c.Fn
		}
	}
	p, err := jitcompile.LowerRegInline(fn.RegCode(), fn)
	if err != nil {
		t.Fatal(err)
	}
	f, err := BuildWith(p, goCallsFeedback{})
	if err != nil {
		t.Fatal(err)
	}
	loads, calls := 0, 0
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			switch {
			case v.Op == OpLoadCell && v.Args[0].Op == OpUpvalueCell:
				loads++
			case v.Op == OpCall && len(v.Calls()) != 0:
				calls++
			case v.Op == OpUpvalueStale:
				t.Fatalf("a stale marker in block b%d", b.ID)
			}
			for _, a := range v.Args {
				if a.Op == OpUpvalueStale {
					t.Fatalf("%v reads a stale marker", v)
				}
			}
		}
	}
	if calls != 100 || loads > 200 {
		t.Fatalf("%d calls of Go, %d loads of captured bindings", calls, loads)
	}
	Optimize(f)
	if err := Check(f); err != nil {
		t.Fatal(err)
	}
}

// An entry -- one after each call left to Go whole here, where Go has gone
// on (ResumeFeedback) -- loads the frame's live slots, not the captured
// bindings' slots: a binding is in its cell, read
// there where it is read (stale at the entry), and the VM's frame has no
// slot for it. Loaded at every entry, each binding's slot made a value no
// one used, which the entry's state kept: a hundred bindings over a
// hundred calls made ten thousand loads, and RegExp's runBlock11, 77
// bindings over 438 calls, 34,767 of them, half its compile.
func TestBuildEntriesLeaveCapturedBindingsInCells(t *testing.T) {
	var src strings.Builder
	src.WriteString("function outer(){var ")
	for i := range 100 {
		if i > 0 {
			src.WriteString(",")
		}
		fmt.Fprintf(&src, "a%d=%d", i, i)
	}
	src.WriteString(";return function f(g){var s=0;")
	for i := range 100 {
		fmt.Fprintf(&src, "g();s+=a%d;", i)
	}
	src.WriteString("return s}}")
	outer := compiledFunctionForTest(t, src.String())
	var fn *bytecode.Function
	for _, c := range outer.Constants {
		if c.Kind == bytecode.ConstFunction {
			fn = c.Fn
		}
	}
	p, err := jitcompile.LowerRegInline(fn.RegCode(), fn)
	if err != nil {
		t.Fatal(err)
	}
	f, err := BuildWith(p, resumedFeedback{})
	if err != nil {
		t.Fatal(err)
	}
	entries, captured, locals := 0, 0, 0
	for _, b := range f.Blocks {
		if b.PC >= 0 {
			continue
		}
		entries++
		for _, v := range b.Values {
			switch {
			case v.Op != OpLoadSlot:
			case v.Aux >= p.UpvalueBase && v.Aux < p.UpvalueBase+p.Upvalues:
				captured++
			case v.Aux < p.UpvalueBase:
				locals++
			}
		}
	}
	if entries < 100 || captured != 0 || locals == 0 {
		t.Fatalf("%d entries load %d captured bindings' slots and %d locals", entries, captured, locals)
	}
	Optimize(f)
	if err := Check(f); err != nil {
		t.Fatal(err)
	}
}

// resumedFeedback knows nothing but that Go has gone on after every
// instruction (ResumeFeedback): the code has an entry after each that has
// one only once Go went on there, an element's write among them.
type resumedFeedback struct{ knowsNothing }

func (resumedFeedback) Resumed(int) bool { return true }

// A chain of phis that only merge -- a loop's numbers at the entry after
// each of hundreds of element writes, which native code goes on past and
// Go after, once it has gone on there -- is unboxed when the last of them
// has an unboxed use: the evidence flows back through every one
// (unboxPhis's worklist), where a pass over the phis until none grew took
// a pass a phi.
func TestOptimizeUnboxesLongPhiChains(t *testing.T) {
	var src strings.Builder
	src.WriteString("function f(g,n){let s=0;for(let i=0;i<n;i++){")
	for range 300 {
		src.WriteString("g[0]=0;")
	}
	src.WriteString("s=s+i}return s}")
	fn := compiledFunctionForTest(t, src.String())
	p, err := jitcompile.LowerReg(fn.RegCode(), fn)
	if err != nil {
		t.Fatal(err)
	}
	f, err := BuildWith(p, resumedFeedback{})
	if err != nil {
		t.Fatal(err)
	}
	Optimize(f)
	if err := Check(f); err != nil {
		t.Fatal(err)
	}
	tagged, float := 0, 0
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			switch {
			case v.Op == OpPhi && v.Type == Tagged:
				tagged++
			case v.Op == OpPhi && v.Type == Float64:
				float++
			}
		}
	}
	// n's, s's and i's at each of the 301 joins unboxed; g's, an array,
	// tagged.
	if tagged > 301 || float < 900 {
		t.Fatalf("%d tagged and %d float phis, want g's 301 tagged and the numbers' 900 or more float", tagged, float)
	}
}

// A call Go makes from native code (GoCall) has no entry after it: Go goes
// on natively after it unless it leaves -- a throw, the runtime stopping,
// the code due to be compiled again -- and then the interpreter runs on to
// the next loop header, where there is one, as from V8's deoptimizations.
// An entry after each had been a join of every live value, a block, and a
// header's loads: a third of the compile of RegExp's run blocks, which
// call built-ins and little else. Nor does it end its block: it is a value
// as any other is.
func TestBuildNoEntriesAfterCallsOfGo(t *testing.T) {
	src := "function f(g,n){let s=0;for(let i=0;i<n;i++){g();g();g();g();s=s+i}return s}"
	fn := compiledFunctionForTest(t, src)
	p, err := jitcompile.LowerReg(fn.RegCode(), fn)
	if err != nil {
		t.Fatal(err)
	}
	// Its loop peeled, though no guard leaves it (PeelAll): the calls
	// are in the copy as in the loop.
	f, err := BuildIn(&Workspace{Peel: PeelAll}, p, goCallsFeedback{})
	if err != nil {
		t.Fatal(err)
	}
	calls, blocks := 0, 0
	for _, b := range f.Blocks {
		n := 0
		for _, v := range b.Values {
			if v.Op == OpCall && len(v.Calls()) == 1 && v.Calls()[0].Go == GoCall {
				n++
			}
		}
		if n != 0 {
			calls += n
			blocks++
		}
	}
	// The function's start alone, its loop's header none (on-stack
	// replacement's code has it); the four calls in one block, as any
	// other values are: the loop's, and its peeled iteration's.
	if f.Peel.Loops != 1 || calls != 8 || len(f.Entries) != 1 || blocks != 2 {
		t.Fatalf("%d calls of Go in %d blocks, %d entries, %d loops peeled, want 8 in 2, 1 and 1", calls, blocks, len(f.Entries), f.Peel.Loops)
	}
	Optimize(f)
	if err := Check(f); err != nil {
		t.Fatal(err)
	}
}

// osrBuilds are p's code for on-stack replacement at each of its loops'
// headers (BuildInAt), built with fb and checked.
func osrBuilds(t *testing.T, p *ir.Program, fb Feedback) []*Func {
	t.Helper()
	var fs []*Func
	seen := map[int]bool{}
	for pc, in := range p.Code {
		if (in.Op != ir.Jump && in.Op != ir.Branch) || in.Target > pc {
			continue
		}
		rpc := int(p.Maps[in.Target].PC)
		if rpc == 0 || seen[rpc] {
			continue
		}
		seen[rpc] = true
		f, err := BuildInAt(new(Workspace), p, fb, rpc)
		if err != nil {
			t.Fatal(err)
		}
		if err := Check(f); err != nil {
			t.Fatal(err)
		}
		fs = append(fs, f)
	}
	return fs
}

// rematerializeUpvalues asks for the sweep after it wherever the function
// has a tagged phi and reads a captured binding's cell, whether or not
// any phi merges only the cell's reads: what the rounds before left dead
// goes in every such function alike, not only where a phi is rewritten.
func TestRematerializeUpvaluesAsksTheSweep(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		src   string
		sweep bool
	}{
		// A tagged phi of the binding u's read and a parameter's, which
		// is no cell's read.
		{"function outer(){var u={};return function f(n,o,p){var s=n>0?u:o;return s===p?o:p}}", true},
		// A tagged phi of two parameters, no captured binding.
		{"function outer(){return function f(n,o,p){var s=n>0?p:o;return s===p?o:p}}", false},
		// The read, no tagged phi.
		{"function outer(){var u={};return function f(o,p){return u===p?o:p}}", false},
	} {
		outer := compiledFunctionForTest(t, c.src)
		var fn *bytecode.Function
		for _, k := range outer.Constants {
			if k.Kind == bytecode.ConstFunction {
				fn = k.Fn
			}
		}
		p, err := jitcompile.LowerRegInline(fn.RegCode(), fn)
		if err != nil {
			t.Fatal(err)
		}
		f, err := BuildWith(p, goCallsFeedback{})
		if err != nil {
			t.Fatal(err)
		}
		if got := rematerializeUpvalues(f); got != c.sweep {
			t.Errorf("%s: rematerializeUpvalues asks the sweep: %v, want %v", c.src, got, c.sweep)
		}
	}
}

func TestTruthOfBoxedNumber(t *testing.T) {
	t.Parallel()
	number := &Value{Type: Float64}
	box := &Value{Op: OpBoxF64, Type: Tagged, Args: []*Value{number}}
	v := &Value{Op: OpTruth, Type: Bool, Args: []*Value{box}, State: &FrameState{}}
	simplify(nil, v)
	if v.Op != OpTruthF64 || v.Args[0] != number || v.State != nil {
		t.Fatal("truth of a boxed number retained the box or its guard")
	}
	for _, tc := range []struct {
		x    float64
		want bool
	}{
		{0, false}, {math.Copysign(0, -1), false}, {math.NaN(), false},
		{math.SmallestNonzeroFloat64, true}, {-2, true}, {math.Inf(1), true},
	} {
		if got := apply(v.Op, v.Aux, val{f: tc.x}, val{}).b; got != tc.want {
			t.Errorf("truth(%g) = %t, want %t", tc.x, got, tc.want)
		}
	}
}

// The failure of the initialization guard restores the sentinel at the
// return PC. Its success returns the actual reference from the property.
func TestPropertyReturnInitState(t *testing.T) {
	t.Parallel()
	fn := compiledFunctionForTest(t, "function f(o){return o.p}")
	p, err := jitcompile.LowerRegInline(fn.RegCode(), fn)
	if err != nil {
		t.Fatal(err)
	}
	f, err := BuildWith(p, siteFeedback{PropertySite{Shape: 1, Index: 1}})
	if err != nil {
		t.Fatal(err)
	}
	Optimize(f)
	slot := -1
	var pc uint32
	for _, b := range f.Blocks {
		for _, v := range b.Values {
			if v.Op == OpCheckInit {
				for i, x := range v.State.All() {
					if x.Op == OpConst && x.Const.Kind == ir.Uninitialized {
						slot, pc = i, v.State.PC
					}
				}
			}
		}
	}
	if slot < 0 {
		t.Fatalf("no return check with a constant failure state:\n%s", f)
	}
	for _, value := range []ir.Value{{Kind: ir.Uninitialized}, {Kind: ir.Opaque, Bits: 1}} {
		slots := make([]ir.Value, f.Locals+f.StackSize)
		slots[paramSlot] = ir.Value{Kind: ir.Opaque}
		heap := Heap{Objects: []Object{{Shape: 1, Props: []ir.Value{{}, value}}, {}}}
		exit, err := EvaluateHeap(f, 0, slots, heap, 0)
		if err != nil {
			t.Fatal(err)
		}
		if value.Kind == ir.Uninitialized {
			if exit.Kind != ir.GuardExit || exit.State.PC != pc || slots[slot] != value {
				t.Fatalf("failed guard: exit %+v, slot %d = %+v", exit, slot, slots[slot])
			}
		} else if exit.Kind != ir.Returned || exit.Value != value {
			t.Fatalf("returned %+v, want %+v", exit, value)
		}
	}
}
