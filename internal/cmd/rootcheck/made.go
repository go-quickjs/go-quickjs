package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"sort"
)

// made is a number made of a reference: a conversion to a type that is none,
// with what is done to it at once.
type made struct {
	pos  token.Pos
	fn   string
	from string // the reference's type
	expr ast.Expr
	op   token.Token // the arithmetic done with it, or ILLEGAL
}

func (m made) String(p *pkgInfo) string {
	at := p.fset.Position(m.pos)
	op := "plain"
	if m.op != token.ILLEGAL {
		op = m.op.String()
	}
	return fmt.Sprintf("%s:%d: %s: %s %s: %s", filepath.Base(at.Filename), at.Line, m.fn, m.from, op, types.ExprString(m.expr))
}

// refName is the name of t where it is a reference's type: one of refs, or one
// of the heap's own.
func refName(p *pkgInfo, refs map[string]bool, t types.Type) string {
	n, ok := types.Unalias(t).(*types.Named)
	if !ok || n.Obj().Pkg() == nil {
		return ""
	}
	o := n.Obj()
	if o.Pkg() == p.pkg && refs[o.Name()] || o.Pkg().Name() == "heap" && (o.Name() == "Ref" || o.Name() == "Value") {
		return o.Name()
	}
	return ""
}

// numbersMade lists the conversions of a reference of the types refs, or of
// the heap's own, to a number, but those only compared or that index.
func numbersMade(p *pkgInfo, refs map[string]bool) (l []made) {
	isRef := func(t types.Type) string { return refName(p, refs, t) }
	for _, f := range p.files {
		name := ""
		var up []ast.Node
		ast.Inspect(f, func(n ast.Node) bool {
			if n == nil {
				up = up[:len(up)-1]
				return true
			}
			up = append(up, n)
			if d, ok := n.(*ast.FuncDecl); ok {
				name = d.Name.Name
			}
			x, ok := n.(*ast.CallExpr)
			if !ok || len(x.Args) != 1 || !p.info.Types[x.Fun].IsType() {
				return true
			}
			from := isRef(p.info.TypeOf(x.Args[0]))
			if from == "" || isRef(p.info.TypeOf(x)) != "" {
				return true
			}
			m := made{pos: x.Pos(), fn: name, from: from, expr: x}
			for i := len(up) - 2; i >= 0; i-- {
				switch u := up[i].(type) {
				case *ast.ParenExpr:
					m.expr = u
					continue
				case *ast.CallExpr:
					if p.info.Types[u.Fun].IsType() {
						if isRef(p.info.TypeOf(u)) != "" {
							return true
						}
						m.expr = u
						continue
					}
					m.expr = u
				case *ast.BinaryExpr:
					switch u.Op {
					case token.EQL, token.NEQ, token.LSS, token.GTR, token.LEQ, token.GEQ, token.LAND, token.LOR:
						if m.op == token.ILLEGAL {
							return true
						}
					default:
						if m.op == token.ILLEGAL {
							m.op = u.Op
						}
						m.expr = u
						continue
					}
				case *ast.IndexExpr:
					return true
				}
				break
			}
			l = append(l, m)
			return true
		})
	}
	sort.Slice(l, func(i, j int) bool { return l[i].pos < l[j].pos })
	return l
}

// innerMade lists the references made by arithmetic, or of an address: those
// that may lead into an object and not to its beginning.
func innerMade(p *pkgInfo, refs map[string]bool) (l []made) {
	isRef := func(t types.Type) bool { return refName(p, refs, t) != "" }
	for _, f := range p.files {
		name := ""
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncDecl:
				name = x.Name.Name
			case *ast.BinaryExpr:
				if (x.Op == token.ADD || x.Op == token.SUB || x.Op == token.OR) && isRef(p.info.TypeOf(x)) && p.info.Types[x].Value == nil {
					l = append(l, made{x.Pos(), name, refName(p, refs, p.info.TypeOf(x)), x, x.Op})
				}
			case *ast.CallExpr:
				if len(x.Args) != 1 || !isRef(p.info.TypeOf(x)) || p.info.Types[x].Value != nil {
					return true
				}
				t := p.info.Types[x.Fun].IsType()
				if s, ok := ast.Unparen(x.Fun).(*ast.SelectorExpr); !t && !(ok && (s.Sel.Name == "RefOf" || s.Sel.Name == "refOf")) {
					return true
				}
				if t {
					if _, ok := ast.Unparen(x.Args[0]).(*ast.BinaryExpr); !ok {
						return true
					}
				}
				l = append(l, made{x.Pos(), name, refName(p, refs, p.info.TypeOf(x)), x, token.ILLEGAL})
			case *ast.AssignStmt:
				if x.Tok != token.ASSIGN && x.Tok != token.DEFINE && isRef(p.info.TypeOf(x.Lhs[0])) {
					l = append(l, made{x.Pos(), name, refName(p, refs, p.info.TypeOf(x.Lhs[0])), x.Lhs[0], x.Tok})
				}
			}
			return true
		})
	}
	sort.Slice(l, func(i, j int) bool { return l[i].pos < l[j].pos })
	return l
}
