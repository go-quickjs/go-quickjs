package main

import (
	"fmt"
	"go/ast"
	"go/types"
	"sort"
	"strings"
)

// uncovered lists where a function of a package outside may have a reference of
// p's in a variable or an expression with the runtime taken by nobody: under no
// call of the script's, no entry (EnterEntry) and no use (BeginUse). A collection
// on another goroutine may come there at any time, and one at the end of an
// entry reads no goroutine's stack. Each function is listed with the first such
// place.
//
// A function is asked where it may run so: one that may be called from outside
// the module, main, and one that has a goroutine of its own; and what these call
// where they have not taken the runtime. One that the runtime calls -- a built-in,
// a job, a module's evaluation -- runs under an entry.
func uncovered(p *pkgInfo, r rules) (out []string) {
	c, _, done := checked(p, r)
	defer done()
	open := c.untaken(func(f *fn) bool { return c.outside(f) && !nativeSig(f.sig) })
	bare := func(e ast.Expr) bool {
		t := c.info.Types[e].Type
		if t == nil || c.info.Types[e].Value != nil || c.info.Types[e].IsType() {
			return false
		}
		own, _ := c.kept(t)
		return own
	}
	for f, by := range open {
		var at ast.Expr
		taken := c.runtimeTaken(f.body())
		ast.Inspect(f.body(), func(n ast.Node) bool {
			if _, ok := n.(*ast.FuncLit); ok || at != nil {
				return false
			}
			x, ok := n.(*ast.CallExpr)
			if !ok || taken.has(x) || c.info.Types[x.Fun].IsType() {
				return true
			}
			if o, ok := c.object(x.Fun).(*types.Func); ok && plain[o.Name()] {
				return true // reads the word alone
			}
			// A call that gives a reference, or is given one.
			for _, e := range append([]ast.Expr{x}, x.Args...) {
				if bare(e) && !c.names(e) {
					at = e
					return false
				}
			}
			return true
		})
		if at == nil {
			continue
		}
		if _, ok := p.notes[p.at(at.Pos())]; ok {
			continue
		}
		out = append(out, fmt.Sprintf("%s: %s has %s with the runtime not taken (%s)", p.fset.Position(at.Pos()), f.name, types.ExprString(at), by.why))
	}
	sort.Strings(out)
	return out
}

// calledIn are the exported functions that the engine calls, each with where it does.
var calledIn = map[string]string{
	"inspector.Target.Paused": "the debugger calls it at a statement, in the frame of the script that has it",
}

// An untakenBy says why a function may run with the runtime taken by nobody, and which
// calls it so, itself where the host or a goroutine does.
type untakenBy struct {
	why  string
	from *fn
}

// untaken are the functions that may run with the runtime taken by nobody, of those that
// asked names: one that a host calls, main or one that has a goroutine of its own, and
// what these call where they have not taken it.
func (c *checker) untaken(asked func(*fn) bool) map[*fn]untakenBy {
	open := map[*fn]untakenBy{}
	var q []*fn
	add := func(f *fn, by untakenBy) {
		if f == nil || f.body() == nil || open[f].why != "" || !asked(f) {
			return
		}
		if by.from == nil {
			by.from = f
		}
		open[f] = by
		q = append(q, f)
	}
	hosts := c.hostHas()
	for _, f := range c.fns {
		// A method that a host cannot call is called by what is given its value as an
		// interface: by the engine, in an entry.
		if c.outside(f) && calledIn[f.name] == "" && f.decl != nil && (f.decl.Name.IsExported() && hosts(f) || f.decl.Name.Name == "main") {
			add(f, untakenBy{why: "a host calls it"})
		}
		if !c.outside(f) || f.body() == nil {
			continue
		}
		ast.Inspect(f.body(), func(n ast.Node) bool {
			if g, ok := n.(*ast.GoStmt); ok {
				for t := range c.valueOf(g.Call.Fun).fns {
					add(t, untakenBy{why: "a goroutine of its own runs it"})
				}
			}
			return true
		})
	}
	for len(q) > 0 {
		f := q[0]
		q = q[1:]
		l := c.runtimeTaken(f.body())
		for _, s := range f.calls {
			// Of a function of the host's nothing says which it is: it is none of ours
			// for being of the type of one.
			if _, ok := c.notes[c.at(s.expr.Pos())]; ok || l.has(s.expr) || strings.Contains(s.sink, hostsCode) {
				continue
			}
			for _, t := range s.to {
				add(t, untakenBy{f.name + " calls it", f})
			}
		}
	}
	return open
}

// hostHas says which exported functions the host can call: those that are no methods, those
// of an exported type, and, of a type that has no name outside, all if the host is given
// one, or those of an interface that the host is given and the type has. An error is asked
// what package errors asks one.
//
// The host is given what an exported function returns, what a function of the host's is
// called with, and what lies in an exported variable or field.
func (c *checker) hostHas() func(f *fn) bool {
	given := map[*types.TypeName]bool{}
	faces := map[*types.Interface]bool{}
	recv := func(f *fn) *types.TypeName {
		if n, ok := deref(f.sig.Recv().Type()).(*types.Named); ok {
			return n.Obj()
		}
		return nil
	}
	seen := map[types.Type]bool{}
	var gives, takes func(t types.Type)
	gives = func(t types.Type) {
		t = deref(t)
		if seen[t] {
			return
		}
		seen[t] = true
		if n, ok := t.(*types.Named); ok {
			given[n.Obj()] = true
		}
		switch u := t.Underlying().(type) {
		case *types.Interface:
			faces[u] = true
		case *types.Struct:
			for v := range u.Fields() {
				if v.Exported() {
					gives(v.Type())
				}
			}
		case *types.Signature:
			for v := range u.Results().Variables() {
				gives(v.Type())
			}
		case interface{ Elem() types.Type }: // a slice, an array, a channel, a map
			gives(u.Elem())
		}
	}
	takes = func(t types.Type) {
		if s, ok := deref(t).Underlying().(*types.Signature); ok {
			for v := range s.Params().Variables() {
				gives(v.Type())
			}
		}
	}
	for pkg := range c.pkgs {
		if pkg == c.pkg {
			continue
		}
		for _, n := range pkg.Scope().Names() {
			switch o := pkg.Scope().Lookup(n).(type) {
			case *types.Var:
				if o.Exported() {
					gives(o.Type())
				}
			case *types.TypeName:
				if o.Exported() {
					gives(o.Type())
					takes(o.Type())
				}
			}
		}
	}
	for _, f := range c.fns {
		if !c.outside(f) || f.decl == nil || !f.decl.Name.IsExported() || f.sig.Recv() != nil && !recv(f).Exported() {
			continue
		}
		for v := range f.sig.Results().Variables() {
			gives(v.Type())
		}
		for v := range f.sig.Params().Variables() {
			takes(v.Type())
		}
	}
	return func(f *fn) bool {
		if f.sig.Recv() == nil {
			return true
		}
		n := recv(f)
		if n == nil || n.Exported() || given[n] {
			return n != nil
		}
		for i := range faces {
			if m, _, _ := types.LookupFieldOrMethod(i, false, nil, f.decl.Name.Name); (m != nil || i == errorType.Underlying() && errorAsked[f.decl.Name.Name]) &&
				types.Implements(types.NewPointer(n.Type()), i) {
				return true
			}
		}
		return false
	}
}

// errorAsked are the methods by which package errors reads an error.
var errorAsked = set("Unwrap", "Is", "As")

// runtimeTaken are the parts of a function's text in which it has taken the runtime, by
// an entry or by a use of its own.
func (g *graph) runtimeTaken(b *ast.BlockStmt) stretches {
	return g.stretches(b, func(name string, x *ast.CallExpr) bool {
		return name == "BeginUse" || name == "BeginClose" || isEntry(name)
	}, "EndUse", "EndUseNow", "Exit", "ExitTo")
}

// plain are the functions that ask a Value's word and nothing it names.
var plain = set("Kind", "IsObject", "IsUndefined", "IsNull", "IsNullish", "IsNumber", "IsString", "IsBool", "IsSymbol", "IsBigInt",
	"NeedsHostRoot", "HeapValue", "Object", "String", "Symbol", "Number", "BoolValue", "wrapValue")

// names reports whether e is a constant's or a primitive's, that names nothing:
// vm.Undefined, vm.Float(x).
func (c *checker) names(e ast.Expr) bool {
	switch x := unparen(e).(type) {
	case *ast.SelectorExpr:
		v, ok := c.object(x).(*types.Var)
		return ok && c.global(v)
	case *ast.CallExpr:
		n := c.callee(x)
		return n == "Float" || n == "Bool" || n == "Int"
	case *ast.CompositeLit:
		return len(x.Elts) == 0
	}
	return false
}

// nativeSig reports whether a function of sig's type is a built-in.
func nativeSig(sig *types.Signature) bool {
	return (&fn{sig: sig}).native() && strings.HasSuffix(sig.Params().At(0).Type().String(), "vm.Runtime")
}
