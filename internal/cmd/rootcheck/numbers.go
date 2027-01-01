package main

import (
	"go/ast"
	"go/types"
	"sort"
	"strings"
)

// recordFields are the fields that have a record's number: the engine's own,
// and those of an object's header and body.
var recordFields = set("recordID", "codeRecordID", "shapeID", "Aux32", "CtorRoot")

// recordFuncs are the functions of the heap whose result is one.
var recordFuncs = set("RegisterRecord")

// recordNumbers are the variables of the package that have a record's number:
// given one of recordFields, or what a function that returns one gives, or an
// operand that has one.
func (c *checker) recordNumbers() map[types.Object]bool {
	nums, gives := map[types.Object]bool{}, map[types.Object]bool{}
	number := func(e ast.Expr) bool {
		for {
			e = unparen(e)
			if x, ok := e.(*ast.CallExpr); ok && len(x.Args) == 1 && c.info.Types[x.Fun].IsType() {
				e = x.Args[0]
				continue
			}
			break
		}
		if t := c.info.TypeOf(e); t == nil || c.info.Types[e].Value != nil {
			return false
		} else if b, ok := t.Underlying().(*types.Basic); !ok || b.Info()&types.IsInteger == 0 {
			return false
		}
		switch x := e.(type) {
		case *ast.Ident:
			return nums[c.info.ObjectOf(x)]
		case *ast.SelectorExpr:
			return recordFields[x.Sel.Name]
		case *ast.CallExpr:
			o := c.object(x.Fun)
			return o != nil && (gives[o] || recordFuncs[o.Name()])
		}
		return false
	}
	for changed := true; changed; {
		changed = false
		mark := func(o types.Object, e ast.Expr) {
			if o != nil && !nums[o] && number(e) {
				nums[o], changed = true, true
			}
		}
		for _, f := range c.fns {
			if f.body() == nil {
				continue
			}
			for _, s := range f.calls {
				for _, t := range s.to {
					for i, a := range s.expr.Args {
						if i < len(t.params) {
							mark(t.params[i], a)
						}
					}
				}
			}
			ast.Inspect(f.body(), func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.FuncLit:
					return x == f.lit
				case *ast.AssignStmt:
					if len(x.Lhs) == len(x.Rhs) {
						for i, l := range x.Lhs {
							if id, ok := l.(*ast.Ident); ok {
								mark(c.info.ObjectOf(id), x.Rhs[i])
							}
						}
					}
				case *ast.ValueSpec:
					for i, id := range x.Names {
						if i < len(x.Values) {
							mark(c.info.ObjectOf(id), x.Values[i])
						}
					}
				case *ast.ReturnStmt:
					if f.decl != nil && len(x.Results) == 1 && number(x.Results[0]) {
						if o := c.info.Defs[f.decl.Name]; !gives[o] {
							gives[o], changed = true, true
						}
					}
				}
				return true
			})
		}
	}
	return nums
}

// numbersHeld lists the variables that have a record's number, and nothing
// that keeps the record, over a call that may collect: the scan of the
// goroutine's stack takes no number for a record, whose own a collection that
// finds it dead gives to the next. A line's gcroot note says why it lives.
func numbersHeld(p *pkgInfo, r rules) (out []held, all int) {
	c, vars, done := checked(p, r)
	defer done()
	nums := c.recordNumbers()
	for _, f := range c.fns {
		if f.body() == nil {
			continue
		}
		for v, x := range vars[f] {
			if !nums[v] || c.litAt(f, v.Pos()) != f && !isParam(f, v) {
				continue
			}
			all++
			if _, ok := p.notes[p.at(v.Pos())]; ok {
				continue
			}
			if s := c.over(f, x, isParam(f, v)); s != nil {
				out = append(out, held{file: base(p.fset.Position(v.Pos()).Filename), fn: f.name, name: v.Name(),
					typ: "a record's number", pos: v.Pos(), call: s, path: s.reach()})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].pos < out[j].pos })
	return out, all
}

// innerUnknown lists the references made by arithmetic or of an address that
// innerFar does not have, noting in used those it has. Values and atoms are
// left out: a value is made of a reference as it is, and an atom leads nowhere.
func innerUnknown(p *pkgInfo, used map[string]bool) (l []made) {
	for _, m := range innerMade(p, set("Object", "String", "Symbol", "BigInt", "upvalue", "accessor")) {
		if m.from == "Value" {
			continue
		}
		k := innerKey(p, m)
		if _, ok := innerFar[k]; !ok {
			l = append(l, m)
		}
		used[k] = true
	}
	return l
}

// innerKey names a reference made by arithmetic as innerFar does.
func innerKey(p *pkgInfo, m made) string {
	return p.pkg.Name() + "." + m.fn + ": " + strings.Join(strings.Fields(types.ExprString(m.expr)), " ")
}
