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
	c, _ := newChecker(p, r)
	taken := map[*fn]stretches{}
	var q []*fn
	open := map[*fn]string{}
	add := func(f *fn, why string) {
		if f != nil && c.outside(f) && f.body() != nil && open[f] == "" && !nativeSig(f.sig) {
			open[f] = why
			q = append(q, f)
		}
	}
	for _, f := range c.fns {
		// A payload's is the collector's to call, and a host is given none.
		if f.decl != nil && (f.decl.Name.IsExported() && f.decl.Name.Name != "TracePayload" || f.decl.Name.Name == "main") {
			add(f, "a host calls it")
		}
		if f.body() == nil {
			continue
		}
		ast.Inspect(f.body(), func(n ast.Node) bool {
			if g, ok := n.(*ast.GoStmt); ok {
				s := &valueSet{fns: map[*fn]bool{}}
				c.addValue(s, g.Call.Fun)
				for t := range s.fns {
					add(t, "a goroutine of its own runs it")
				}
			}
			return true
		})
	}
	for len(q) > 0 {
		f := q[0]
		q = q[1:]
		l := c.stretches(f.body(), func(name string, x *ast.CallExpr) bool {
			return name == "BeginUse" || name == "BeginClose" || name == "EnterEntry" || name == "EnterGuard" || name == "enterHost"
		}, "EndUse", "Exit", "ExitTo")
		taken[f] = l
		for _, s := range f.calls {
			if l.has(s.expr) {
				continue
			}
			for _, t := range s.to {
				add(t, f.name+" calls it")
			}
		}
	}
	bare := func(e ast.Expr) bool {
		t := c.info.Types[e].Type
		if t == nil || c.info.Types[e].Value != nil || c.info.Types[e].IsType() {
			return false
		}
		own, _ := c.kept(t)
		return own
	}
	for f, why := range open {
		var at ast.Expr
		ast.Inspect(f.body(), func(n ast.Node) bool {
			if _, ok := n.(*ast.FuncLit); ok || at != nil {
				return false
			}
			x, ok := n.(*ast.CallExpr)
			if !ok || taken[f].has(x) || c.info.Types[x.Fun].IsType() {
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
		out = append(out, fmt.Sprintf("%s: %s has %s with the runtime not taken (%s)", p.fset.Position(at.Pos()), f.name, types.ExprString(at), why))
	}
	sort.Strings(out)
	return out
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

// overTurns lists the references that a function outside has in a variable of its
// own over a call that ends a turn, or runs jobs: the collection there reads the
// goroutine's stack only under a frame or a use.
func overTurns(p *pkgInfo, r rules) (out []string) {
	r.sinks, r.words = set("Runtime.PollGoGC", "Runtime.GC", "Runtime.DrainJobs"), false
	c, vars := newChecker(p, r)
	for _, f := range c.fns {
		if !c.outside(f) || f.body() == nil {
			continue
		}
		for v, x := range vars[f] {
			param := isParam(f, v)
			if own, _ := c.kept(v.Type()); !own || x.pinned || !param && (v.Pos() < f.body().Pos() || v.Pos() > f.body().End() || c.litAt(f, v.Pos()) != f) {
				continue
			}
			if _, ok := p.notes[p.at(v.Pos())]; ok {
				continue
			}
			if s := c.over(f, x, param); s != nil {
				out = append(out, fmt.Sprintf("%s: %s: %s is held over %s: %s", p.fset.Position(v.Pos()), f.name, v.Name(), p.at(s.expr.Pos()), s.reach()))
			}
		}
	}
	sort.Strings(out)
	return out
}
