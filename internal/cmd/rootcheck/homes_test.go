package main

import (
	"go/ast"
	"go/constant"
	"go/types"
	"testing"
)

// TestArgumentHomes holds what a collection reads above an entry's frame
// (heap.ArgumentHomes) to the arguments and results of the functions that have an
// entry's guard: enough for the one that has most, and not a word more, for each is one
// of the host's own.
func TestArgumentHomes(t *testing.T) {
	if testing.Short() {
		t.Skip("type-checks package vm and those that use it")
	}
	t.Parallel()
	ofModule(t)
	p, err := loaded("quickjs_jit,quickjs_wasm", "internal/vm", around...)
	if err != nil {
		t.Fatal(err)
	}
	var homes int64
	for _, pkg := range p.pkg.Imports() {
		if o, ok := pkg.Scope().Lookup("ArgumentHomes").(*types.Const); ok {
			homes, _ = constant.Int64Val(o.Val())
		}
	}
	sizes := types.SizesFor("gc", "amd64") // as on arm64, the other that has an end
	g, done := linked(p, vmRules())
	defer done()
	most, by, n := int64(0), "", 0
	for _, f := range g.fns {
		if f.sig == nil || f.body() == nil || hostEntries[f.name] {
			continue
		}
		has := false
		for _, s := range f.calls {
			for _, to := range s.to {
				has = has || hostEntries[to.name] && hasGuard(s.expr)
			}
		}
		if !has {
			continue
		}
		n++
		words := int64(0)
		add := func(v *types.Var) { words += (sizes.Sizeof(v.Type()) + 7) / 8 }
		if r := f.sig.Recv(); r != nil {
			add(r)
		}
		for v := range f.sig.Params().Variables() {
			add(v)
		}
		for v := range f.sig.Results().Variables() {
			add(v)
		}
		if words > most {
			most, by = words, f.name
		}
	}
	if n < 30 {
		t.Errorf("only %d functions have an entry's guard", n)
	}
	if homes != most {
		t.Errorf("a collection reads %d words above an entry's frame; %s has %d of arguments and results, the most of %d functions", homes, by, most, n)
	}
}

// hasGuard reports whether x is given the address of a variable of its function's.
func hasGuard(x *ast.CallExpr) bool {
	for _, a := range x.Args {
		if u, ok := a.(*ast.UnaryExpr); ok {
			if _, ok := u.X.(*ast.Ident); ok {
				return true
			}
		}
	}
	return false
}
