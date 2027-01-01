package mir

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// A keep cell is a slot of the level's frame (keepDisp): its displacement
// is from the operands' register (each backend's kvr), never from the
// context's (regCtx, a64Ctx), where it had been while the cells were the
// context's. An inlined push's store of its result, written against the
// context after the cells had moved, wrote the array's length over the
// context and left its keep cell stale: an exit then copied a stale
// reference from the cell into the interpreter's frame.
//
// keepBaseFindings holds every use of a keep cell's displacement to that
// rule, as a whitelist: a displacement keepDisp gives -- directly, through
// a variable, arithmetic, a conversion, a parameter of a method it is
// passed to or the result of one that returns it -- may only be an
// argument right after c.kvr() in a call, the base and displacement an
// instruction addresses together. Any other use is a finding, the
// context's register or any other base alike.
func keepBaseFindings(fset *token.FileSet, files []*ast.File) []string {
	return frameBaseFindings(fset, files, keepRule)
}

// frameRule is a kind of the frame's slots: the methods that give their
// displacements, the bases a displacement may be added to, and the
// methods that may add it to another, which say why.
type frameRule struct {
	what    string
	sources []string
	base    func(ast.Expr) bool
	exempt  map[string]bool
}

// keepRule is the keep cells': from the operands' register alone.
var keepRule = frameRule{what: "a keep cell's displacement", sources: []string{"keepDisp"}, base: isKvr}

// spillRule is the spill slots': from the operands' register, which the
// spill accessors name as each backend's (regStack, a64Stack); and in
// the arithmetic that borrows DX, from its saved Stack (spillBase); in
// clearSpillRefs, from the operands' first the context names, which an
// entry loads into that register after.
var spillRule = frameRule{what: "a spill slot's displacement", sources: []string{"spillDisp"},
	base: func(e ast.Expr) bool {
		return isKvr(e) || isCall(e, "spillBase") || isIdent(e, "regStack") || isIdent(e, "a64Stack")
	},
	exempt: map[string]bool{"clearSpillRefs": true}}

// headerRule is the level's header words': slots of the frame past its
// keep cells (layHeader), from the operands' register; in headerAt and
// functionAt, from the operands' first its base holds.
var headerRule = frameRule{what: "a header word's displacement", sources: []string{"hvo"},
	// ownBase is the operands' register wherever ownDisp is a header
	// word's: the level's own words.
	base: func(e ast.Expr) bool { return isKvr(e) || isCall(e, "ownBase") },
	// headerAt and functionAt lay a frame's header from the operands' first a register
	// holds before the operands' register is the frame's; genFrame the
	// generator's words so (abi.LevelGenObject, LevelGenCursor).
	exempt: map[string]bool{"headerAt": true, "functionAt": true, "genFrame": true}}

// frameBaseFindings is keepBaseFindings for rule's slots.
func frameBaseFindings(fset *token.FileSet, files []*ast.File, rule frameRule) []string {
	funcs := map[string]*ast.FuncDecl{}
	var order []string
	for _, f := range files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil || fd.Recv == nil {
				continue
			}
			key := recvName(fd) + "." + fd.Name.Name
			funcs[key] = fd
			order = append(order, key)
		}
	}
	// Methods by name alone, for a call c.m(...) whose receiver's type the
	// walk does not know: every backend's method of that name.
	byName := map[string][]string{}
	for _, k := range order {
		n := funcs[k].Name.Name
		byName[n] = append(byName[n], k)
	}
	sources := map[string]bool{}
	for _, s := range rule.sources {
		sources[s] = true
	}
	tainted := map[string]map[int]bool{}
	// pairs are the methods that return a base and a displacement from
	// it, or several such pairs, as each backend's spill accessor and
	// callWords do.
	pairs := map[string]bool{}
	var findings []string
	seen := map[string]bool{}
	report := func(p token.Pos, what string) {
		s := fmt.Sprintf("%s: %s", fset.Position(p), what)
		if !seen[s] {
			seen[s] = true
			findings = append(findings, s)
		}
	}
	for changed := true; changed; {
		changed = false
		for _, k := range order {
			fd := funcs[k]
			if sources[fd.Name.Name] && !strings.Contains(fd.Name.Name, "Operand") && containsString(rule.sources, fd.Name.Name) || rule.exempt[fd.Name.Name] {
				continue
			}
			vars := map[*ast.Object]bool{}
			bases := map[*ast.Object]bool{}
			isBase := func(e ast.Expr) bool {
				if id, ok := e.(*ast.Ident); ok && id.Obj != nil && bases[id.Obj] {
					return true
				}
				return rule.base(e)
			}
			for i, id := range paramIdents(fd) {
				if tainted[k][i] && id != nil && id.Obj != nil {
					vars[id.Obj] = true
				}
			}
			// Twice, so that a variable assigned after a use in a loop
			// before it is known at that use.
			for pass := 0; pass < 2; pass++ {
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.AssignStmt:
						if call, ok := n.Rhs[0].(*ast.CallExpr); ok && len(n.Rhs) == 1 && len(n.Lhs) >= 2 && len(n.Lhs)%2 == 0 && isSourceCall(call, pairs) {
							for i, l := range n.Lhs {
								if id, ok := l.(*ast.Ident); ok && id.Obj != nil {
									if i%2 == 0 {
										bases[id.Obj] = true
									} else {
										vars[id.Obj] = true
									}
								}
							}
							return true
						}
						for i, rhs := range n.Rhs {
							if !keepTainted(rhs, vars, sources) {
								continue
							}
							lhs := n.Lhs
							if len(n.Rhs) == len(n.Lhs) {
								lhs = n.Lhs[i : i+1]
							}
							for _, l := range lhs {
								if id, ok := l.(*ast.Ident); ok {
									if id.Obj != nil {
										vars[id.Obj] = true
									}
								} else if pass == 1 {
									report(l.Pos(), rule.what+" stored in "+exprString(fset, l))
								}
							}
						}
					case *ast.ValueSpec:
						for i, v := range n.Values {
							if keepTainted(v, vars, sources) && i < len(n.Names) && n.Names[i].Obj != nil {
								vars[n.Names[i].Obj] = true
							}
						}
					case *ast.ReturnStmt:
						if pairsOf(n.Results, isBase, func(e ast.Expr) bool { return keepTainted(e, vars, sources) }) {
							if !pairs[fd.Name.Name] {
								pairs[fd.Name.Name] = true
								changed = true
							}
							return true
						}
						for _, r := range n.Results {
							if keepTainted(r, vars, sources) && !sources[fd.Name.Name] {
								sources[fd.Name.Name] = true
								changed = true
							}
						}
					case *ast.CompositeLit:
						for _, e := range n.Elts {
							if kv, ok := e.(*ast.KeyValueExpr); ok {
								e = kv.Value
							}
							if pass == 1 && keepTainted(e, vars, sources) {
								report(e.Pos(), rule.what+" stored in a composite literal")
							}
						}
					case *ast.CallExpr:
						if pass == 1 {
							checkKeepCall(fset, rule, isBase, n, vars, sources, byName, funcs, tainted, &changed, report)
						}
					}
					return true
				})
			}
		}
	}
	sort.Strings(findings)
	return findings
}

// checkKeepCall checks each argument of call that holds a keep cell's
// displacement: right after c.kvr(), or passed to a method of the
// package's, whose parameter then holds one.
func checkKeepCall(fset *token.FileSet, rule frameRule, isBase func(ast.Expr) bool, call *ast.CallExpr, vars map[*ast.Object]bool, sources map[string]bool, byName map[string][]string, funcs map[string]*ast.FuncDecl, tainted map[string]map[int]bool, changed *bool, report func(token.Pos, string)) {
	if isConversion(call) || isSourceCall(call, sources) || isIdent(call.Fun, "frameSlot") || isSelector(call.Fun, "abi", "FrameOffset") {
		// frameSlot and abi.FrameOffset name a slot of the frame by its
		// displacement from the operands' register (numberSlotAddr, an
		// exit's description).
		return
	}
	for i, arg := range call.Args {
		if !keepTainted(arg, vars, sources) {
			continue
		}
		if i > 0 && isBase(call.Args[i-1]) {
			continue
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && isIdent(sel.X, "c") {
			if keys := byName[sel.Sel.Name]; len(keys) != 0 {
				for _, k := range keys {
					if tainted[k] == nil {
						tainted[k] = map[int]bool{}
					}
					if !tainted[k][i] && i < len(paramIdents(funcs[k])) {
						tainted[k][i] = true
						*changed = true
					}
				}
				continue
			}
		}
		base := "no base"
		if i > 0 {
			base = exprString(fset, call.Args[i-1])
		}
		report(arg.Pos(), fmt.Sprintf("%s %s against %s in %s", rule.what, exprString(fset, arg), base, exprString(fset, call.Fun)))
	}
}

// keepTainted reports whether e's value is derived from a keep cell's
// displacement: a source's call, or a variable that holds one, through
// arithmetic and conversions, not through another call's result.
func keepTainted(e ast.Expr, vars map[*ast.Object]bool, sources map[string]bool) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if found {
			return false
		}
		switch n := n.(type) {
		case *ast.CallExpr:
			if isSourceCall(n, sources) {
				found = true
				return false
			}
			return isConversion(n)
		case *ast.FuncLit:
			return false
		case *ast.Ident:
			if n.Obj != nil && vars[n.Obj] {
				found = true
			}
		}
		return true
	})
	return found
}

// pairsOf reports whether results are bases and displacements from them,
// in pairs, each displacement one the rule holds (tainted): what a method
// that gives a base and a displacement together returns.
func pairsOf(results []ast.Expr, isBase, tainted func(ast.Expr) bool) bool {
	if len(results) < 2 || len(results)%2 != 0 {
		return false
	}
	for i := 0; i < len(results); i += 2 {
		if !isBase(results[i]) || !tainted(results[i+1]) {
			return false
		}
	}
	return true
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func isSourceCall(call *ast.CallExpr, sources map[string]bool) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && isIdent(sel.X, "c") && sources[sel.Sel.Name]
}

func isConversion(call *ast.CallExpr) bool {
	id, ok := call.Fun.(*ast.Ident)
	if !ok {
		return false
	}
	switch id.Name {
	case "int", "int8", "int16", "int32", "int64", "uint", "uint8", "uint16", "uint32", "uint64", "uintptr":
		return true
	}
	return false
}

// isCall reports whether e is a call of c.name.
func isCall(e ast.Expr, name string) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && isIdent(sel.X, "c") && sel.Sel.Name == name
}

func isKvr(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok || len(call.Args) != 0 {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && isIdent(sel.X, "c") && sel.Sel.Name == "kvr"
}

func isSelector(e ast.Expr, x, sel string) bool {
	s, ok := e.(*ast.SelectorExpr)
	return ok && isIdent(s.X, x) && s.Sel.Name == sel
}

func isIdent(e ast.Expr, name string) bool {
	id, ok := e.(*ast.Ident)
	return ok && id.Name == name
}

func recvName(fd *ast.FuncDecl) string {
	t := fd.Recv.List[0].Type
	if s, ok := t.(*ast.StarExpr); ok {
		t = s.X
	}
	if id, ok := t.(*ast.Ident); ok {
		return id.Name
	}
	return "?"
}

func paramIdents(fd *ast.FuncDecl) []*ast.Ident {
	var out []*ast.Ident
	for _, f := range fd.Type.Params.List {
		if len(f.Names) == 0 {
			out = append(out, nil)
		}
		out = append(out, f.Names...)
	}
	return out
}

func exprString(fset *token.FileSet, e ast.Node) string {
	var b strings.Builder
	if err := printer.Fprint(&b, fset, e); err != nil {
		return fmt.Sprintf("%T", e)
	}
	return b.String()
}

// TestKeepCellsFromOperands holds the package's emitters to the keep
// cells' base (keepBaseFindings): every displacement of a keep cell is
// addressed from the operands' register, on every backend.
func TestKeepCellsFromOperands(t *testing.T) {
	t.Parallel()
	fset, files := mirSources(t)
	for _, f := range keepBaseFindings(fset, files) {
		t.Error(f)
	}
}

// mirSources is the package's sources, its tests' left out.
func mirSources(t *testing.T) (*token.FileSet, []*ast.File) {
	fset := token.NewFileSet()
	paths, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var files []*ast.File
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	if len(files) == 0 {
		t.Fatal("no source files")
	}
	return fset, files
}

// TestSpillSlotsFromOperands holds the spill slots to their base
// (spillRule) as TestKeepCellsFromOperands holds the keep cells.
func TestSpillSlotsFromOperands(t *testing.T) {
	t.Parallel()
	fset, files := mirSources(t)
	for _, f := range frameBaseFindings(fset, files, spillRule) {
		t.Error(f)
	}
}

// TestHeaderWordsFromOperands holds the header words to their base
// (headerRule) as TestKeepCellsFromOperands holds the keep cells.
func TestHeaderWordsFromOperands(t *testing.T) {
	t.Parallel()
	fset, files := mirSources(t)
	for _, f := range frameBaseFindings(fset, files, headerRule) {
		t.Error(f)
	}
}

// TestKeepCellsFromOperandsFinds holds the check itself to what it must
// find: the store an inlined push made of its result against the
// context's register, through a variable, an argument and a method's
// parameter, and a displacement returned; and what it must let be.
func TestKeepCellsFromOperandsFinds(t *testing.T) {
	t.Parallel()
	src := `package mir

func (c *compiler) bad(v int) {
	at := c.keepDisp(v)
	c.a.Store(c.kvr(), at+c.enc.NumOffset, scratchA)
	c.a.Store(regCtx, at+c.enc.NumOffset, scratchA)
	c.helper(at + 8)
	c.a.Load(scratchA, c.kvr(), c.keepDisp(v)+c.enc.RefOffset)
	c.a.AddImm(dst, c.kvr(), int64(c.keepDisp(v)), true)
	c.a.Lea(dst, scratchB, int32(c.disp(v)))
}

func (c *compiler) helper(off int32) {
	c.a.Load(scratchB, c.kvr(), off)
	c.a.Load(scratchB, a64Ctx, off+8)
}

func (c *compiler) disp(v int) int32 { return c.keepDisp(v) }
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "keepbase_probe.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := keepBaseFindings(fset, []*ast.File{f})
	want := []string{
		// Sorted as text: line 10 before line 6.
		"keepbase_probe.go:10:25: a keep cell's displacement int32(c.disp(v)) against scratchB",
		"keepbase_probe.go:15:29: a keep cell's displacement off + 8 against a64Ctx",
		"keepbase_probe.go:6:20: a keep cell's displacement at + c.enc.NumOffset against regCtx",
	}
	if len(got) != len(want) {
		t.Fatalf("findings %q, want %d", got, len(want))
	}
	for i, w := range want {
		if !strings.HasPrefix(got[i], w) {
			t.Errorf("finding %d: %q, want %q...", i, got[i], w)
		}
	}
	for _, g := range got {
		if !strings.Contains(g, "against") {
			t.Errorf("finding %q names no base", g)
		}
	}
}
