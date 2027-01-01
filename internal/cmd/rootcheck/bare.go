package main

import (
	"go/ast"
	"go/types"
	"sort"
)

// vmBare are the functions that give a reference with nothing said of who keeps
// it, and nobody asked whether the runtime is had: hostaccess.Pinned is for the
// packages, and these are for tests.
func vmBare() map[string]bool { return set("hostaccess.Unwrap") }

// bareUses lists where a function of names is called, or taken as a value. That
// it is set, as a variable, is no use.
func bareUses(p *pkgInfo, names map[string]bool) (found []string) {
	var at []*ast.Ident
	for _, f := range p.files {
		set := map[*ast.Ident]bool{}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				for _, l := range n.Lhs {
					switch l := l.(type) {
					case *ast.Ident:
						set[l] = true
					case *ast.SelectorExpr:
						set[l.Sel] = true
					}
				}
			case *ast.Ident:
				o := p.info.Uses[n]
				if o == nil || set[n] || !names[p.name(o, o.Name())] {
					return true
				}
				if _, ok := o.(*types.PkgName); !ok && p.global(o) {
					at = append(at, n)
				}
			}
			return true
		})
	}
	sort.Slice(at, func(i, j int) bool { return at[i].Pos() < at[j].Pos() })
	for _, id := range at {
		found = append(found, p.at(id.Pos())+": "+id.Name+" keeps nothing and asks nothing: it is for tests (hostaccess.Pinned)")
	}
	return found
}
