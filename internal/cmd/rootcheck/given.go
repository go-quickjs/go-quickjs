package main

import (
	"go/ast"
	"go/types"
	"slices"
	"sort"
)

// This file finds what the packages outside give the host that has no root of the host's:
// the host may keep an error or a value for as long as it likes, and asks nobody.

// A giving is something that the host is given, and what is wrong with it.
type giving struct {
	at, fn, what string
}

func (g giving) String() string { return g.at + ": " + g.fn + ": " + g.what }

// givenHosts lists what the exported functions, methods and fields of the packages outside
// give the host with no root, and what the functions of the host's that they call are given:
// the engine's own error, a value with no root, or a type of the engine's that names one.
// commands are left out, which have no host.
func givenHosts(p *pkgInfo, r rules, commands ...string) (out []giving) {
	c, _, done := checked(p, r)
	defer done()
	add := func(n ast.Node, fn, what string) {
		if _, ok := p.notes[p.at(n.Pos())]; !ok {
			out = append(out, giving{p.at(n.Pos()), fn, what})
		}
	}
	const raw = "may be the engine's own error, whose value has no root"
	isError := func(t types.Type) bool {
		return t != nil && types.Implements(t, errorType.Underlying().(*types.Interface))
	}
	for _, f := range c.fns {
		if !c.outside(f) || slices.Contains(commands, f.pkg.Name()) || f.body() == nil {
			continue
		}
		for _, s := range f.calls {
			if s.sink == "" || s.own {
				continue
			}
			for _, a := range s.expr.Args {
				if isError(c.info.Types[a].Type) && c.raw(a) {
					add(a, f.name, types.ExprString(a)+", which the host's code is given, "+raw)
				}
			}
		}
		if f.decl == nil || !f.decl.Name.IsExported() {
			continue
		}
		public := true // and not a method of a type that only the engine is given
		if r := f.sig.Recv(); r != nil {
			n, ok := deref(r.Type()).(*types.Named)
			public = ok && n.Obj().Exported()
		}
		for v := range f.sig.Results().Variables() {
			if own, far := c.kept(v.Type()); public && !isError(v.Type()) && (own || far) {
				add(f.decl, f.name, "it gives a "+types.TypeString(v.Type(), types.RelativeTo(f.pkg))+", which names a value and has no root")
			}
		}
		if !c.rawErrors[f] {
			continue
		}
		ast.Inspect(f.body(), func(n ast.Node) bool {
			switch s := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.ReturnStmt:
				for _, e := range s.Results {
					t := c.info.Types[e]
					if l, ok := t.Type.(*types.Tuple); !t.IsNil() && (ok && l.Len() != 0 && isError(l.At(l.Len()-1).Type()) || isError(t.Type)) && c.raw(e) {
						add(e, f.name, types.ExprString(e)+", which it returns, "+raw)
					}
				}
				if len(s.Results) == 0 {
					add(s, f.name, "what it returns "+raw)
				}
			}
			return true
		})
	}
	for _, file := range p.files {
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CompositeLit:
				t := deref(c.info.Types[x].Type)
				field := r.rootOf[c.typeName(t)]
				if field == "" || len(x.Elts) == 0 {
					break
				}
				names := false
				for i, e := range x.Elts {
					to := t.Underlying().(*types.Struct).Field(i)
					if kv, ok := e.(*ast.KeyValueExpr); ok {
						to, e = c.info.Uses[kv.Key.(*ast.Ident)].(*types.Var), kv.Value
					}
					v := c.info.Types[e]
					if to.Name() == field && !v.IsNil() {
						return true
					}
					own, far := c.kept(to.Type())
					names = names || (own || far) && v.Value == nil // a constant names nothing
				}
				if names {
					add(x, c.typeName(t), "a value that has no root")
				}
			case *ast.TypeSpec:
				o := c.info.Defs[x.Name]
				st, ok := o.Type().Underlying().(*types.Struct)
				if !ok || !o.Exported() || o.Pkg() == p.pkg || slices.Contains(commands, o.Pkg().Name()) {
					break
				}
				for v := range st.Fields() {
					if own, far := c.kept(v.Type()); v.Exported() && (own || far) {
						add(x, c.typeName(o.Type()), "its "+v.Name()+" names a value and has no root")
					}
				}
			}
			return true
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return slices.Compact(out)
}

// deref is what t points to, or t.
func deref(t types.Type) types.Type {
	if p, ok := t.Underlying().(*types.Pointer); ok {
		return types.Unalias(p.Elem())
	}
	return types.Unalias(t)
}
