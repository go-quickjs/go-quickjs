package mir

import (
	"bytes"
	"testing"

	jscompile "github.com/go-quickjs/go-quickjs/internal/compiler"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
	"github.com/go-quickjs/go-quickjs/internal/parser"
)

// additionsFeedback has each property's site as site.
type additionsFeedback struct {
	arm64BenchFeedback
	site ssa.PropertySite
}

func (f additionsFeedback) Property(int) (ssa.PropertySite, bool) { return f.site, true }

// A write that may add the property to objects of several layouts loads the
// layout's number once for all it compares it with, and once more after an
// addition whose layout a later one shares: that one is left past the
// compare too, by the prototypes.
func TestAdditionsLoadTheLayoutOnce(t *testing.T) {
	t.Parallel()
	const aux = 0x14
	var amd amd64.Asm
	var arm arm64.Asm
	amd.LoadU32(scratchB, scratchA, aux)
	arm.LoadU32(a64B, a64A, aux)
	loads := map[string][]byte{}
	for arch, finish := range map[string]func() ([]byte, error){"amd64": amd.Finish, "arm64": arm.Finish} {
		b, err := finish()
		if err != nil {
			t.Fatal(err)
		}
		loads[arch] = b
	}
	add := func(from uintptr) *ssa.PropertyAdd { return &ssa.PropertyAdd{From: from, Next: 0x9000, Slot: 1} }
	for _, tc := range []struct {
		name  string
		from  []uintptr
		loads int
	}{
		{"one", []uintptr{0x1000}, 1},
		{"four", []uintptr{0x1000, 0x2000, 0x3000, 0x4000}, 1},
		{"four, the first and third of one layout", []uintptr{0x1000, 0x2000, 0x1000, 0x4000}, 2},
	} {
		ast, err := parser.Parse(`function f(o, n) { for (let i = 0; i < n; i++) o.x = i }`, parser.Options{})
		if err != nil {
			t.Fatal(err)
		}
		fn, err := jscompile.Compile(ast, jscompile.Options{})
		if err != nil {
			t.Fatal(err)
		}
		p, err := jitcompile.LowerReg(fn.Constants[0].Fn.RegCode(), fn.Constants[0].Fn)
		if err != nil {
			t.Fatal(err)
		}
		site := ssa.PropertySite{Add: add(tc.from[0])}
		for _, from := range tc.from[1:] {
			site.Adds = append(site.Adds, add(from))
		}
		f, err := ssa.BuildWith(p, additionsFeedback{site: site})
		if err != nil {
			t.Fatal(err)
		}
		ssa.Optimize(f)
		writes := 0
		for _, b := range f.Blocks {
			for _, v := range b.Values {
				if v.Op == ssa.OpPropWrite {
					writes++
				}
			}
		}
		if writes == 0 {
			t.Fatalf("%s: the build made no write", tc.name)
		}
		f.ShapeIDRoom(6)
		for _, id := range []uint32{9, 1, 2, 3, 2, 4} {
			f.SetShapeID(uintptr(id)*0x1000, id)
		}
		for arch, load := range loads {
			compile := compileAMD64
			if arch == "arm64" {
				compile = compileARM64
			}
			var w Workspace
			w.init()
			code, err := compile(&w, f, abi.Encoding{ValueSize: 8, StoreRef: 1, CallGo: 1, HeaderAux32: aux, FlagLogged: 4}, Settings())
			if err != nil {
				t.Fatalf("%s, %s: %v", tc.name, arch, err)
			}
			if n := bytes.Count(code.Bytes, load); n != tc.loads*writes {
				t.Errorf("%s, %s: the layout's number is loaded %d times for %d writes, want %d for each", tc.name, arch, n, writes, tc.loads)
			}
		}
	}
}

// A store that also writes existing slots or can try another
// transition must still dispatch on a miss.
func TestOnlyAddition(t *testing.T) {
	t.Parallel()
	add := &ssa.PropertyAdd{From: 1, Next: 2, Slot: 1}
	v := ssa.Value{Op: ssa.OpPropWrite, IC: &ssa.InlineCache{Add: add}}
	if !onlyAddition(&v) {
		t.Fatal("single transition has no fallback")
	}
	for _, ic := range []ssa.InlineCache{
		{Adds: []*ssa.PropertyAdd{add}},
		{Cases: []ssa.PropertyCase{{Shape: 3}}},
		{Mega: true}, {Scan: true}, {Holders: &ssa.HolderChain{}},
	} {
		ic.Add = add
		v.IC = &ic
		if onlyAddition(&v) {
			t.Errorf("lost fallback for %+v", ic)
		}
	}
	v.IC = &ssa.InlineCache{Add: add}
	v.Const.Bits = 3
	if onlyAddition(&v) {
		t.Fatal("lost the fixed slot")
	}
}

func TestFollowsAddition(t *testing.T) {
	t.Parallel()
	o := &ssa.Value{Op: ssa.OpObjectOf}
	write := func(from, next uintptr) *ssa.Value {
		return &ssa.Value{Op: ssa.OpPropWrite, Args: []*ssa.Value{o, {Op: ssa.OpConst}},
			IC: &ssa.InlineCache{Add: &ssa.PropertyAdd{From: from, Next: next}}}
	}
	a, b := write(1, 2), write(2, 3)
	if !followsAddition(a, b) {
		t.Fatal("lost the layout installed by the first write")
	}
	if followsAddition(&ssa.Value{Op: ssa.OpPoll}, b) || followsAddition(a, write(3, 4)) {
		t.Fatal("a poll or a different layout needs the check")
	}
	a.Type = ssa.Bool
	if followsAddition(a, b) {
		t.Fatal("a write that can miss did not necessarily install the layout")
	}
	a.Type = ssa.None
	b.Args[0] = &ssa.Value{Op: ssa.OpObjectOf}
	if followsAddition(a, b) {
		t.Fatal("two different receivers")
	}
}

func TestToldAcrossFallthrough(t *testing.T) {
	t.Parallel()
	o := &ssa.Value{Op: ssa.OpLoadSlot}
	b := &ssa.Block{Kind: ssa.BlockPlain}
	next := &ssa.Block{Preds: []*ssa.Block{b}}
	b.Succs = []*ssa.Block{next}
	c := core{told: []*ssa.Value{o}}
	c.endTold(b, next)
	if !c.isTold(o) {
		t.Fatal("lost the receiver on a plain fallthrough")
	}
	c.noteTold(&ssa.Value{Op: ssa.OpPoll})
	if c.isTold(o) {
		t.Fatal("a poll can clear the logged bit")
	}
	check := func(reason string, following *ssa.Block) {
		t.Helper()
		c.told = append(c.told[:0], o)
		c.endTold(b, following)
		if c.isTold(o) {
			t.Errorf("kept the receiver at %s", reason)
		}
	}
	check("the end of the function", nil)
	check("an unrelated block", &ssa.Block{Preds: []*ssa.Block{{}}})
	next.LoopHeader = true
	check("a loop header", next)
	next.LoopHeader = false
	next.PC = -1
	check("an entry", next)
	next.PC = 0
	next.Preds = append(next.Preds, &ssa.Block{})
	check("a join", next)
}
