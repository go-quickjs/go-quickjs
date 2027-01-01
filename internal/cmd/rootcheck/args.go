package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"sort"
)

// An argWrite is a write into values that are not the writer's to change: the
// arguments a built-in is given, or a list the collector reads as it grows.
type argWrite struct {
	in   *fn
	at   token.Pos
	of   string
	what string
}

func (w argWrite) String(p *pkgInfo) string {
	return p.at(w.at) + ": " + w.in.name + " writes into " + w.what + " (" + w.of + ")"
}

// argChecker finds the functions that write into a slice they are given.
type argChecker struct {
	g *graph
	// writes has, of each parameter that its function writes into, itself or by
	// one it calls, where.
	writes map[*types.Var]argWrite
	// from are the functions whose first result is what a call of the one asked
	// for gave.
	from map[*fn]bool
}

func newArgChecker(p *pkgInfo) *argChecker {
	c := &argChecker{g: newGraph(p), writes: map[*types.Var]argWrite{}, from: map[*fn]bool{}}
	for again := true; again; {
		again = false
		for _, f := range c.g.fns {
			if f.body() == nil || f.sig == nil {
				continue
			}
			for i := range f.sig.Params().Len() {
				v := f.sig.Params().At(i)
				if _, ok := c.writes[v]; ok || !isSlice(v.Type()) {
					continue
				}
				if w, ok := c.written(f, v); ok {
					w.what = "the arguments it was given"
					c.writes[v], again = w, true
				}
			}
		}
	}
	return c
}

// checkGathered lists the writes into what the function named, a list's that the
// collector reads as it grows (heldList.values), gives: a value put in another
// place of the list, by a sort of it, may come where a collection has looked, which
// the next one passes over. Who sorts holds a list of its own.
func checkGathered(p *pkgInfo, name string) (found []argWrite, all int) {
	c := newArgChecker(p)
	for _, f := range c.g.fns {
		if f.name == name {
			c.from[f] = true
		}
	}
	for n := 0; n != len(c.from); {
		n = len(c.from)
		for _, f := range c.g.fns {
			if f.body() == nil || f.sig == nil || c.from[f] || f.sig.Results().Len() == 0 || !isSlice(f.sig.Results().At(0).Type()) {
				continue
			}
			same := c.aliases(f, nil)
			ast.Inspect(f.body(), func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.FuncLit:
					return false
				case *ast.ReturnStmt:
					if len(n.Results) != 0 && c.is(n.Results[0], same) {
						c.from[f] = true
					}
				}
				return true
			})
		}
	}
	for _, f := range c.g.fns {
		if f.body() == nil || c.from[f] && f.name == name {
			continue
		}
		if w, ok := c.written(f, nil); ok {
			w.what = "a list that the collector has seen in part"
			found = append(found, w)
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].at < found[j].at })
	return found, len(c.from)
}

// checkArgs lists the writes into the arguments of the functions that take what the
// type named (NativeFunc) does, a leaf's and a constructor's too, in the package and
// those read with it, by them or by what they give them to. The
// caller's values may lie where a collection has seen them, a handle's place or
// a register, and is not told of another put there; nor are they the callee's:
// a frame's own arguments are read again by its arguments object.
func checkArgs(p *pkgInfo, name string) (found []argWrite, all int) {
	c := newArgChecker(p)
	o := p.pkg.Scope().Lookup(name)
	if o == nil {
		return nil, 0
	}
	for _, f := range c.g.fns {
		if f.sig == nil || f.body() == nil || f.sig.Recv() != nil || !begins(f.sig, o.Type().Underlying().(*types.Signature)) {
			continue
		}
		all++
		if w, ok := c.writes[f.sig.Params().At(2)]; ok {
			found = append(found, w)
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].at < found[j].at })
	return found, all
}

// begins reports whether sig takes what of does, and it may be more.
func begins(sig, of *types.Signature) bool {
	n := of.Params().Len()
	if sig.Params().Len() < n || sig.Variadic() {
		return false
	}
	for i := range n {
		if !types.Identical(sig.Params().At(i).Type(), of.Params().At(i).Type()) {
			return false
		}
	}
	return true
}

func isSlice(t types.Type) bool {
	_, ok := t.Underlying().(*types.Slice)
	return ok
}

// aliases are f's variables that have the values of v, a parameter, or a part of
// them, or with no v, of what a function of from gave.
func (c *argChecker) aliases(f *fn, v *types.Var) map[types.Object]bool {
	same := map[types.Object]bool{}
	if v != nil {
		same[v] = true
	}
	set := func(l, r ast.Expr) {
		if o, ok := c.g.object(l).(*types.Var); ok && !o.IsField() && c.is(r, same) {
			same[o] = true
		}
	}
	for n := -1; n != len(same); {
		n = len(same)
		ast.Inspect(f.body(), func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				for i, r := range n.Rhs {
					set(n.Lhs[i], r)
				}
			case *ast.ValueSpec:
				for i, r := range n.Values {
					set(n.Names[i], r)
				}
			}
			return true
		})
	}
	return same
}

// written is where f writes into what v, a parameter, was as f was called, or with
// no v, into what a function of from gave.
func (c *argChecker) written(f *fn, v *types.Var) (w argWrite, found bool) {
	same := c.aliases(f, v)
	is := func(e ast.Expr) bool { return c.is(e, same) }
	if v != nil {
		// Where f gives v others at its own level it is no longer what the
		// caller gave.
		for _, s := range f.body().List {
			if a, ok := s.(*ast.AssignStmt); ok && a.Tok == token.ASSIGN && len(a.Lhs) == 1 && c.g.object(a.Lhs[0]) == v && !is(a.Rhs[0]) {
				is = func(e ast.Expr) bool { return c.is(e, same) && (e.Pos() < a.End() || c.root(e) != v) }
				break
			}
		}
	}
	note := func(at token.Pos, e ast.Expr) {
		if !found {
			w, found = argWrite{in: f, at: at, of: types.ExprString(e)}, true
		}
	}
	elem := func(e ast.Expr) {
		if x, ok := unparen(e).(*ast.IndexExpr); ok && is(x.X) {
			note(e.Pos(), e)
		}
	}
	ast.Inspect(f.body(), func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for _, l := range n.Lhs {
				elem(l)
			}
		case *ast.IncDecStmt:
			elem(n.X)
		case *ast.UnaryExpr:
			if n.Op == token.AND {
				elem(n.X)
			}
		case *ast.CallExpr:
			c.call(n, is, note)
		}
		return true
	})
	return w, found
}

// call notes that x writes into one of its arguments.
func (c *argChecker) call(x *ast.CallExpr, is func(ast.Expr) bool, note func(token.Pos, ast.Expr)) {
	o := c.g.object(x.Fun)
	switch o := o.(type) {
	case *types.Builtin:
		// append writes past the end of a slice that has room there.
		if n := o.Name(); (n == "copy" || n == "clear" || n == "append") && is(x.Args[0]) && !full(x.Args[0]) {
			note(x.Pos(), x)
		}
	case *types.Func:
		if t := c.g.byObj[o.Origin()]; t != nil {
			for i, a := range x.Args {
				if i < t.sig.Params().Len() && (!t.sig.Variadic() || i < t.sig.Params().Len()-1 || x.Ellipsis != 0) && is(a) {
					if _, ok := c.writes[t.sig.Params().At(i)]; ok {
						note(x.Pos(), x)
					}
				}
			}
		} else if o.Pkg() != nil && o.Pkg().Path() == "slices" && writesInPlace[o.Name()] && is(x.Args[0]) {
			note(x.Pos(), x)
		}
	}
}

// writesInPlace are the functions of package slices that write into the slice
// they are given first.
var writesInPlace = set("Sort", "SortFunc", "SortStableFunc", "Reverse", "Delete", "DeleteFunc", "Insert", "Replace", "Compact", "CompactFunc")

// full reports whether e is a slice cut with its room, which an append copies.
func full(e ast.Expr) bool {
	x, ok := unparen(e).(*ast.SliceExpr)
	return ok && x.Slice3
}

// is reports whether e is the values of a variable of same, or a part of them.
func (c *argChecker) is(e ast.Expr, same map[types.Object]bool) bool {
	if x, ok := c.cut(e).(*ast.CallExpr); ok {
		o, _ := c.g.object(x.Fun).(*types.Func)
		return o != nil && c.from[c.g.byObj[o.Origin()]]
	}
	return same[c.root(e)]
}

// cut is what e is a part of.
func (c *argChecker) cut(e ast.Expr) ast.Expr {
	for {
		x, ok := unparen(e).(*ast.SliceExpr)
		if !ok {
			return unparen(e)
		}
		e = x.X
	}
}

// root is the variable that e is, or is a part of.
func (c *argChecker) root(e ast.Expr) types.Object {
	if x, ok := c.cut(e).(*ast.Ident); ok {
		return c.g.object(x)
	}
	return nil
}
