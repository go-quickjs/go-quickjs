package mir

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// rawKeys are the places in f that read an operation's or a call's Key as it is and not
// as flags: masked, shifted, or compared with a constant.
func rawKeys(fset *token.FileSet, f *ast.File) []string {
	flags := map[ast.Node]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		x, ok := n.(*ast.BinaryExpr)
		if !ok {
			return true
		}
		switch x.Op {
		case token.AND, token.SHR:
			flags[x.X] = true
		case token.EQL, token.NEQ:
			switch y := x.Y.(type) {
			case *ast.BasicLit:
				flags[x.X] = true
			case *ast.SelectorExpr: // a constant of ssa's
				if p, ok := y.X.(*ast.Ident); ok && p.Name == "ssa" {
					flags[x.X] = true
				}
			}
		}
		return true
	})
	var raw []string
	ast.Inspect(f, func(n ast.Node) bool {
		if s, ok := n.(*ast.SelectorExpr); ok && s.Sel.Name == "Key" && !flags[s] {
			raw = append(raw, fset.Position(s.Sel.Pos()).String())
		}
		return true
	})
	return raw
}

// TestCodeTakesNamesFromNameKey: no code is made of a name's number but what NameKey
// gives, which panics for an operation that ssa.Func.Names passes over. A heap with
// checks looks up the numbers Names gives, and one it does not give could come to stand
// for another name unseen. (ProtoKey and the encoding's LengthKey are names that every
// runtime has for good.)
func TestCodeTakesNamesFromNameKey(t *testing.T) {
	t.Parallel()
	files, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	given := 0
	for _, e := range files {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, e.Name(), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, at := range rawKeys(fset, f) {
			t.Errorf("%s: Key is read as it is: a name's number is NameKey's", at)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if s, ok := n.(*ast.SelectorExpr); ok && s.Sel.Name == "NameKey" {
				given++
			}
			return true
		})
	}
	if given < 20 {
		t.Errorf("NameKey is asked in %d places, want 20 at the least", given)
	}

	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "probe.go", `package mir
func probe(c *compiler, v *ssa.Value, site *ssa.CallSite) {
	_ = v.Key&ssa.TailWindow != 0 || v.Key == 1 || v.Key == ssa.FrameRoomLevels
	_ = int64(v.Key >> 6)
	c.movImm(0, uint64(v.Key))
	key := site.Key
	_ = v.Key != c.enc.LengthKey
}`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := rawKeys(fset, f), []string{"probe.go:5:23", "probe.go:6:14", "probe.go:7:8"}; !slices.Equal(got, want) {
		t.Errorf("of a probe %q are found, want %q", got, want)
	}
}

// TestNamesGivesWhatNameKeyDoes: of every operation and call, Names gives the
// number that the code is given, or the code is given none.
func TestNamesGivesWhatNameKeyDoes(t *testing.T) {
	t.Parallel()
	key := func(f func() uint32) (k uint32, ok bool) {
		defer func() { ok = recover() == nil }()
		return f(), true
	}
	check := func(what string, v *ssa.Value, k uint32, ok bool) {
		t.Helper()
		var got, want []uint32
		(&ssa.Func{Blocks: []*ssa.Block{{Values: []*ssa.Value{v}}}}).Names(func(k uint32) { got = append(got, k) })
		if ok {
			want = []uint32{k}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: Names gives %d, the code is given %d", what, got, want)
		}
	}
	named := 0
	for op := ssa.Op(0); !strings.HasPrefix(op.String(), "op"); op++ {
		for _, upvalue := range []bool{false, true} {
			v := &ssa.Value{Op: op, Key: 77, Upvalue: upvalue}
			v.Const.Bits = 78
			k, ok := key(v.NameKey)
			if ok {
				named++
			}
			check(op.String(), v, k, ok)
		}
	}
	for _, site := range []*ssa.CallSite{
		{Go: ssa.GoCall}, {Go: ssa.GoCall, Method: true}, {}, {Accessor: ssa.AccessorGet}, {DefineNext: true},
		{Go: ssa.GoCall, Accessor: ssa.AccessorGet},
		{Go: ssa.GoCall, Accessor: ssa.AccessorSet}, {Go: ssa.GoKeyedWrite}, {Go: ssa.GoClosure}, {Go: ssa.GoAddProp},
	} {
		site.Key = 79
		v := &ssa.Value{Op: ssa.OpCall, IC: &ssa.InlineCache{Calls: []*ssa.CallSite{site}}}
		k, ok := key(site.NameKey)
		check(fmt.Sprintf("a call, %+v", *site), v, k, ok)
	}
	if named < 10 {
		t.Errorf("%d operations have a name, want 10 at the least", named)
	}
}
