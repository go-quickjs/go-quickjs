package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"sort"
	"strings"
)

// The rule (docs/engine-heap-design.md, "Go code and the collector"): a
// collection may run in every call that can run script or reaches a
// safepoint, and it finds a reference the engine's Go code holds only in the
// value stack, in a handle, in a payload or record it traces, or -- where
// the collector scans the goroutine's stack -- in a word of that stack. A
// reference in memory of Go's own heap is found by none of these.

// A rules says what the check knows of the engine's own names.
type rules struct {
	// refs are the types that are references themselves.
	refs map[string]bool
	// rooted are types whose every value is reached from the runtime's
	// roots or is a record or cache of the collector's: a pointer to one
	// held over a collection keeps nothing that the collector does not see.
	rooted map[string]bool
	// pins are the functions that root what they are given until the scope
	// they are called in is closed.
	pins map[string]bool
	// closes are those that root the error they are given, and nothing
	// else, while they run.
	closes map[string]bool
	// parts are types whose every value is a part of an object's payload,
	// which is traced with it.
	parts map[string]bool
	// lists are the functions whose result is written whole before each
	// use, so that no reference in it is wanted over a call.
	lists map[string]bool
	// sinks are the functions a collection may run in; cut those from
	// which none is reached though their code names one.
	sinks, cut map[string]bool
	// safe are the functions whose result needs no root of its own, each
	// with the reason; through are those whose result is their argument.
	safe, through map[string]bool
	// rootOf are the types outside that name a value for the host, and the field that has
	// its root: a literal with a value and without that names one that nothing keeps.
	rootOf map[string]string
	// words has the collector find what lies in a word of the goroutine's
	// stack; without it, a reference in a local variable is reported too.
	words bool
	// open takes every entry of the host's for one that lets collections run.
	open bool
	// taken has the calls count only where nobody has the runtime (runtimeTaken).
	taken bool
}

type held struct {
	file, fn, name, typ string
	pos                 token.Pos
	call                *callSite
	path                string
}

type checker struct {
	*graph
	rules
	parents map[ast.Node]ast.Node
	// args are the types each type parameter stands for, of the calls read.
	args map[*types.TypeParam][]types.Type
	// rawErrors are the functions outside that return an error of p's as it is.
	rawErrors map[*fn]bool
	// raw reports whether an error, by itself or in one that has it, may be such a one.
	raw func(e ast.Expr) bool
	// passes are those outside that return an error they are given.
	passes map[*fn]bool
	// lastSets is what lastSet found.
	lastSets map[setAt]ast.Expr
	memo     map[types.Type][2]bool
	// asking are the types that kept has come to in this round, found what it has of each
	// as yet, and more whether the round has found more than the one before.
	asking map[types.Type]bool
	found  map[types.Type][2]bool
	more   bool
}

// kept says where a value of type t has references: in its own words, and
// in memory it points to.
//
// A type may have itself in it, by way of others: what is found of one of these is only
// right once it is of all, so they are asked again until nothing more is found.
func (c *checker) kept(t types.Type) (own, far bool) {
	t = types.Unalias(t)
	if m, ok := c.memo[t]; ok {
		return m[0], m[1]
	}
	if c.asking != nil {
		if c.asking[t] {
			return c.found[t][0], c.found[t][1]
		}
		c.asking[t] = true
		own, far = c.kept1(t)
		if m := [2]bool{own, far}; m != c.found[t] {
			c.found[t], c.more = m, true
		}
		return
	}
	c.found, c.more = map[types.Type][2]bool{}, true
	for c.more {
		c.asking, c.more = map[types.Type]bool{}, false
		c.kept(t)
	}
	for t := range c.asking {
		c.memo[t] = c.found[t]
	}
	c.asking = nil
	return c.memo[t][0], c.memo[t][1]
}

func (c *checker) kept1(t types.Type) (own, far bool) {
	if types.Identical(t, errorType) {
		return false, true // what a script threw (Thrown)
	}
	if a, ok := t.(*types.Pointer); ok && c.isRooted(a) {
		return
	}
	if p, ok := t.(*types.TypeParam); ok {
		// What a function is made for.
		for _, a := range c.args[p] {
			o, f := c.kept(a)
			own, far = own || o, far || f
		}
		return
	}
	if n, ok := t.(*types.Named); ok && n.Obj().Pkg() != nil {
		name := c.name(n.Obj(), n.Obj().Name())
		switch {
		case n.Obj().Pkg() == c.pkg && c.refs[name]:
			return true, false
		case strings.HasSuffix(n.Obj().Pkg().Path(), "/internal/heap"):
			return name == "Ref" || name == "Value" || strings.HasPrefix(name, "Traced"), false
		case !c.pkgs[n.Obj().Pkg()], c.rooted[name]:
			return
		}
	}
	through := func(e types.Type) bool { a, b := c.kept(e); return a || b }
	switch u := t.Underlying().(type) {
	case *types.Tuple:
		for i := 0; i < u.Len(); i++ {
			// An error beside a result is nil where the result is used.
			if a, b := c.kept(u.At(i).Type()); !types.Identical(u.At(i).Type(), errorType) {
				own, far = own || a, far || b
			}
		}
	case *types.Slice:
		return false, through(u.Elem())
	case *types.Array:
		return c.kept(u.Elem())
	case *types.Pointer:
		return false, through(u.Elem())
	case *types.Chan:
		return false, through(u.Elem())
	case *types.Map:
		return false, through(u.Elem()) || through(u.Key())
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			// An error that a struct of a package outside keeps is the public
			// API's, whose value has a root (quickjs.Error).
			if f := u.Field(i); f.Pkg() != c.pkg && types.Identical(f.Type(), errorType) {
				continue
			}
			a, b := c.kept(u.Field(i).Type())
			own, far = own || a, far || b
		}
	}
	return
}

// payload reports whether t is a pointer to what the collector traces for
// the object it belongs to.
func (c *checker) payload(t types.Type) bool {
	if c.parts[c.typeName(t)] {
		return true
	}
	if _, ok := types.Unalias(t).Underlying().(*types.Pointer); !ok {
		return false
	}
	m, _, _ := types.LookupFieldOrMethod(t, true, nil, "TracePayload")
	return m != nil
}

// A variable is what a function does with one local variable or parameter.
type variable struct {
	v      *types.Var
	decl   token.Pos
	defs   []ast.Node // where it is given a value that is not zero
	uses   []ast.Node
	stores []ast.Expr // the references put in it
	pinned bool
	mades  []ast.Expr // what makes the memory it points to, here
	froms  []ast.Expr // what it is given whole
	fills  []ast.Node // where something is put into a part of it
	grown  bool       // append may have moved it to Go's heap
	boxed  bool       // of a type with interfaces, one of which has a reference
	busy   bool       // safeVar is at it
}

// callee names what the call calls: Type.method, or function.
func (c *checker) callee(x *ast.CallExpr) string {
	o, ok := c.object(x.Fun).(*types.Func)
	if !ok {
		if id, ok := unparen(x.Fun).(*ast.Ident); ok {
			return id.Name
		}
		return ""
	}
	if r := o.Type().(*types.Signature).Recv(); r != nil {
		return c.name(o, typeName(r.Type())+"."+o.Name())
	}
	return c.name(o, o.Name())
}

// isRooted reports whether t is one of the rooted types, or a pointer to one.
func (c *checker) isRooted(t types.Type) bool {
	if a, ok := t.Underlying().(*types.Pointer); ok {
		if a, ok := a.Elem().Underlying().(*types.Array); ok && a.Len() == 1<<16 {
			return true // the value stack, from a frame's window on
		}
	}
	return c.rooted[c.typeName(t)]
}

// safeExpr reports whether what e gives needs no root: it holds no
// reference, or one that is held elsewhere for as long as this function
// runs -- by its caller, a frame, a pin, the runtime itself.
func (c *checker) safeExpr(f *fn, vars map[*types.Var]*variable, e ast.Expr) bool {
	e = unparen(e)
	tv := c.info.Types[e]
	if tv.Value != nil || tv.IsNil() || tv.Type != nil && !c.keepsAny(tv.Type) {
		return true
	}
	if x, ok := e.(*ast.CallExpr); ok && c.publicError(x) {
		return true
	}
	if c.outside(f) && tv.Type != nil && types.Identical(tv.Type, errorType) && c.raw != nil && !c.raw(e) {
		return true
	}
	switch x := e.(type) {
	case *ast.KeyValueExpr:
		return c.safeExpr(f, vars, x.Value)
	case *ast.CompositeLit:
		for _, y := range x.Elts {
			if !c.safeExpr(f, vars, y) {
				return false
			}
		}
		return true
	case *ast.CallExpr:
		n := c.callee(x)
		if n == "make" || n == "new" || c.safe[n] {
			return true
		}
		if t := c.info.Types[x.Fun]; !c.through[n] && !t.IsType() && n != "append" {
			return false
		}
		for _, a := range x.Args {
			if !c.safeExpr(f, vars, a) {
				return false
			}
		}
		if s, ok := unparen(x.Fun).(*ast.SelectorExpr); ok && c.through[n] {
			return c.safeExpr(f, vars, s.X)
		}
		return true
	case *ast.UnaryExpr:
		return c.safeExpr(f, vars, x.X)
	case *ast.StarExpr:
		return c.safeExpr(f, vars, x.X)
	case *ast.TypeAssertExpr:
		return c.safeExpr(f, vars, x.X)
	}
	// A part of a variable: the package's, the runtime's, or one looked at.
	for y := e; ; {
		if t := c.info.Types[y].Type; t != nil && (c.isRooted(t) || c.words && y != e && c.payload(t)) {
			return true
		}
		switch z := unparen(y).(type) {
		case *ast.Ident:
			v, ok := c.object(z).(*types.Var)
			return ok && c.safeVar(f, vars, v)
		case *ast.SelectorExpr:
			if _, ok := c.info.Selections[z]; !ok {
				return true
			}
			y = z.X
		case *ast.IndexExpr:
			y = z.X
		case *ast.SliceExpr:
			y = z.X
		case *ast.StarExpr:
			y = z.X
		case *ast.UnaryExpr:
			y = z.X
		case *ast.CallExpr:
			return c.safeExpr(f, vars, z)
		default:
			return false
		}
	}
}

// publicError reports whether x is a call that gives an error, or a function's
// results with one, of a package other than p: the public API's have a root
// (quickjs.Error), and those of Go's library name nothing of the engine's.
func (c *checker) publicError(x *ast.CallExpr) bool {
	o, ok := c.object(x.Fun).(*types.Func)
	if !ok || o.Pkg() == nil || o.Pkg() == c.pkg {
		return false
	}
	sig := o.Type().(*types.Signature)
	for i := range sig.Results().Len() {
		t := sig.Results().At(i).Type()
		if own, far := c.kept(t); (own || far) && !types.Identical(t, errorType) {
			return false
		}
	}
	return !c.rawErrors[c.byObj[o.Origin()]]
}

// rootedMemory reports whether x only ever is a part of the value stack, or
// of other memory the collector reads: what is put in it is seen there.
func (c *checker) rootedMemory(x *variable) bool {
	if _, ok := x.v.Type().Underlying().(*types.Slice); !ok || len(x.froms) == 0 || len(x.froms) != len(x.defs) {
		return false
	}
	for _, e := range x.froms {
		for {
			if t := c.info.Types[e].Type; t != nil && (c.isRooted(t) || c.words && c.payload(t)) {
				break
			}
			switch z := unparen(e).(type) {
			case *ast.SliceExpr:
				e = z.X
				continue
			case *ast.SelectorExpr:
				if _, ok := c.info.Selections[z]; ok {
					e = z.X
					continue
				}
			}
			return false
		}
	}
	return true
}

func (c *checker) safeVar(f *fn, vars map[*types.Var]*variable, v *types.Var) bool {
	if c.global(v) {
		return true
	}
	x := vars[v]
	if x == nil || x.pinned {
		return true
	}
	if x.busy {
		return true
	}
	for i, p := range f.all() {
		if p == v {
			// The caller keeps what it passes in a word; what it passes by
			// a pointer it is asked for (params).
			own, _ := c.kept(v.Type())
			return own || f.native() && i == 2
		}
	}
	if len(x.froms) == 0 && len(x.stores) == 0 {
		return false
	}
	for _, e := range x.stores {
		if y, ok := unparen(e).(*ast.CallExpr); ok && c.lists[c.callee(y)] {
			return true
		}
	}
	x.busy = true
	defer func() { x.busy = false }()
	if c.rootedMemory(x) {
		return true
	}
	if len(x.mades) != 0 && c.filled(f, x) {
		return false
	}
	for _, l := range [2][]ast.Expr{x.froms, x.stores} {
		for _, e := range l {
			if !c.safeExpr(f, vars, e) {
				return false
			}
		}
	}
	return true
}

// madeByCall reports whether v is given what a call makes that the compiler
// has inlined, on the stack.
func (c *checker) madeByCall(v *types.Var, e ast.Expr) bool {
	p, ok := types.Unalias(v.Type()).(*types.Pointer)
	return ok && c.stackAt[c.at(e.Pos())+" "+typeName(p)]
}

func (c *checker) zero(e ast.Expr) bool {
	switch x := unparen(e).(type) {
	case *ast.Ident:
		return x.Name == "nil"
	case *ast.CompositeLit:
		if _, ok := c.info.Types[x].Type.Underlying().(*types.Map); ok {
			return false // what is put in it is no assignment to its variable
		}
		return len(x.Elts) == 0
	case *ast.BasicLit:
		return true
	}
	return false
}

// root is the variable an expression is a part of: v of v.f[i].g[:n].
func (c *checker) root(e ast.Expr) *types.Var {
	for {
		switch x := unparen(e).(type) {
		case *ast.Ident:
			v, _ := c.object(x).(*types.Var)
			return v
		case *ast.SelectorExpr:
			if _, ok := c.info.Selections[x]; !ok {
				return nil
			}
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.SliceExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.UnaryExpr:
			if x.Op != token.AND {
				return nil
			}
			e = x.X
		default:
			return nil
		}
	}
}

func (c *checker) keepsAny(t types.Type) bool {
	if t == nil {
		return false
	}
	a, b := c.kept(t)
	return a || b
}

// variables reads body, literals included: what they use, the function uses
// where the literal stands.
func (c *checker) variables(f *fn) map[*types.Var]*variable {
	vars := map[*types.Var]*variable{}
	body := f.body()
	get := func(v *types.Var) *variable {
		if v == nil || v.IsField() || !c.pkgs[v.Pkg()] || c.global(v) {
			return nil
		}
		x := vars[v]
		if x == nil {
			x = &variable{v: v, decl: v.Pos()}
			vars[v] = x
		}
		return x
	}
	type source struct { // what a variable is an element of, for the calls in within, a range over it, or anywhere
		of     *types.Var
		within ast.Node
	}
	derived := map[*types.Var][]source{}
	refilled := map[ast.Expr]bool{} // the arrays named by an assignment to all their elements
	assign := func(l, r ast.Expr, at ast.Node) {
		v := c.root(l)
		x := get(v)
		if x == nil {
			return
		}
		if _, ok := unparen(l).(*ast.Ident); ok {
			if r == nil || !c.zero(r) {
				x.defs = append(x.defs, at)
			}
			if r == nil {
				return
			}
			if u := c.root(r); u != nil && u != v && !c.oneOf(r) {
				derived[v] = append(derived[v], source{of: u})
			}
			if !c.zero(r) {
				x.froms = append(x.froms, r)
			}
			switch y := unparen(r).(type) {
			case *ast.CallExpr:
				if c.madeByCall(v, r) {
					x.mades = append(x.mades, r)
				}
				if id, ok := unparen(y.Fun).(*ast.Ident); ok && id.Name == "append" && len(y.Args) > 0 {
					if c.root(y.Args[0]) == v {
						x.grown = true
						x.stores = append(x.stores, y.Args[1:]...)
					} else {
						x.stores = append(x.stores, y.Args...)
					}
					return
				}
				if id, ok := unparen(y.Fun).(*ast.Ident); ok && (id.Name == "make" || id.Name == "new") {
					x.mades = append(x.mades, r)
					return
				}
			case *ast.CompositeLit:
				x.mades = append(x.mades, r)
				x.stores = append(x.stores, y.Elts...)
				return
			case *ast.UnaryExpr:
				if y.Op == token.AND {
					if cl, ok := unparen(y.X).(*ast.CompositeLit); ok {
						x.mades = append(x.mades, r)
						x.stores = append(x.stores, cl.Elts...)
						return
					}
				}
			}
			x.stores = append(x.stores, r)
			return
		}
		x.uses, x.fills = append(x.uses, at), append(x.fills, at)
		if i, ok := unparen(l).(*ast.IndexExpr); ok {
			if _, ok := c.info.Types[i.X].Type.Underlying().(*types.Map); ok {
				x.stores = append(x.stores, i.Index)
			}
		}
		if r == nil {
			r = l
		}
		x.stores = append(x.stores, r)
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch s := n.(type) {
		case *ast.SendStmt:
			if x := get(c.root(s.Chan)); x != nil {
				x.fills, x.stores = append(x.fills, s), append(x.stores, s.Value)
			}
		case *ast.AssignStmt:
			if v := c.refills(s); v != nil {
				if x := get(v); x != nil {
					x.defs, x.froms, x.stores = append(x.defs, s), append(x.froms, s.Rhs...), append(x.stores, s.Rhs...)
					for _, l := range s.Lhs {
						refilled[unparen(unparen(l).(*ast.IndexExpr).X)] = true
					}
					return true
				}
			}
			for i, l := range s.Lhs {
				if len(s.Lhs) == len(s.Rhs) {
					assign(l, s.Rhs[i], s)
				} else {
					assign(l, nil, s)
					if id, ok := unparen(l).(*ast.Ident); ok {
						if v := c.root(id); get(v) != nil && c.madeByCall(v, s.Rhs[0]) {
							get(v).mades = append(get(v).mades, s.Rhs[0])
						}
					}
					if x := get(c.root(l)); x != nil {
						x.stores = append(x.stores, s.Rhs[0])
					}
				}
			}
		case *ast.ValueSpec:
			for i, id := range s.Names {
				v, _ := c.info.Defs[id].(*types.Var)
				x := get(v)
				if x == nil {
					continue
				}
				switch {
				case i < len(s.Values):
					assign(id, s.Values[i], s)
				case len(s.Values) == 1:
					x.defs, x.stores = append(x.defs, s), append(x.stores, s.Values[0])
				}
			}
		case *ast.RangeStmt:
			src := c.root(s.X)
			for _, e := range []ast.Expr{s.Key, s.Value} {
				if e == nil {
					continue
				}
				if v := c.root(e); v != nil {
					if x := get(v); x != nil {
						x.defs = append(x.defs, s)
						if src != nil {
							derived[v] = append(derived[v], source{src, s})
						}
						x.stores = append(x.stores, s.X)
					}
				}
			}
		case *ast.Ident:
			if v, ok := c.info.Uses[s].(*types.Var); ok && !refilled[s] {
				if x := get(v); x != nil {
					if a, ok := c.parents[s].(*ast.AssignStmt); ok {
						for _, l := range a.Lhs {
							if l == ast.Expr(s) {
								return true
							}
						}
					}
					x.uses = append(x.uses, s)
				}
			}
		}
		return true
	})
	for v, x := range vars {
		if c.keepsAny(v.Type()) || !c.hasInterface(v.Type(), 0) {
			continue
		}
		for _, e := range x.stores {
			if t := c.info.Types[e].Type; t != nil && !types.IsInterface(t) && c.keepsAny(t) && c.info.Types[e].Value == nil {
				x.boxed = true
			}
		}
	}
	// What a pin names, and what that is an element of, is rooted.
	var pin func(v *types.Var, at ast.Node, d int)
	pin = func(v *types.Var, at ast.Node, d int) {
		x := get(v)
		if x == nil || x.pinned && d > 0 || d > 4 || !c.keepsAny(v.Type()) && !c.hasInterface(v.Type(), 0) {
			return
		}
		x.pinned = true
		for _, u := range derived[v] {
			if u.within == nil || within(at, u.within) {
				pin(u.of, at, d+1)
			}
		}
	}
	ast.Inspect(body, func(n ast.Node) bool {
		x, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		closes := c.closes[c.callee(x)]
		if !c.pins[c.callee(x)] && !closes {
			return true
		}
		for _, a := range x.Args {
			if closes && !types.Identical(c.info.Types[a].Type, errorType) {
				continue
			}
			ast.Inspect(a, func(m ast.Node) bool {
				if id, ok := m.(*ast.Ident); ok {
					if v, ok := c.info.Uses[id].(*types.Var); ok && !c.partOnly(id, a) {
						pin(v, x, 0)
					}
				}
				return true
			})
		}
		return true
	})
	return vars
}

// oneOf reports whether e is, or is a part of, some of the elements of what may have others:
// a slice with an end of its own, or an element by an index that is no variable of a loop
// round it.
func (c *checker) oneOf(e ast.Expr) bool {
	for {
		switch x := unparen(e).(type) {
		case *ast.IndexExpr:
			if !c.everyIndex(x) {
				return true
			}
			e = x.X
		case *ast.SelectorExpr:
			e = x.X
		case *ast.SliceExpr:
			if !wholeSlice(x) {
				return true
			}
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.UnaryExpr:
			e = x.X
		default:
			return false
		}
	}
}

// wholeSlice reports whether x is all of what it slices.
func wholeSlice(x *ast.SliceExpr) bool { return x.Low == nil && x.High == nil }

// everyIndex reports whether x's index is a variable that a loop round x declares. A loop's
// number is taken to go over all of them.
func (c *checker) everyIndex(x *ast.IndexExpr) bool {
	id, ok := unparen(x.Index).(*ast.Ident)
	if !ok {
		return false
	}
	v := c.object(id)
	for l := c.loop(x); l != nil; l = c.loop(l) {
		switch l := l.(type) {
		case *ast.ForStmt:
			if l.Init != nil && v.Pos() >= l.Init.Pos() && v.Pos() < l.Init.End() {
				return true
			}
		case *ast.RangeStmt:
			if l.Key != nil && v.Pos() >= l.Key.Pos() && v.Pos() < l.Key.End() {
				return true
			}
		}
	}
	return false
}

// partOnly reports whether e, where id stands, has only a part of what id's variable has:
// some of its elements (oneOf), or a field that has no reference, or beside which another has one.
func (c *checker) partOnly(id *ast.Ident, e ast.Expr) bool {
	for n := ast.Node(id); n != ast.Node(e); {
		if x, ok := c.parents[n].(*ast.IndexExpr); ok && ast.Node(x.X) == n {
			if !c.everyIndex(x) {
				return true
			}
			n = x
			continue
		}
		if x, ok := c.parents[n].(*ast.SliceExpr); ok && ast.Node(x.X) == n {
			if !wholeSlice(x) {
				return true
			}
			n = x
			continue
		}
		s, ok := c.parents[n].(*ast.SelectorExpr)
		if !ok || ast.Node(s.X) != n {
			return false
		}
		sel := c.info.Selections[s]
		if sel == nil || sel.Kind() != types.FieldVal {
			return false
		}
		if !c.keepsAny(sel.Type()) {
			return true
		}
		t := sel.Recv()
		if p, ok := t.Underlying().(*types.Pointer); ok {
			t = p.Elem()
		}
		if u, ok := t.Underlying().(*types.Struct); ok {
			for f := range u.Fields() {
				if f != sel.Obj() && c.keepsAny(f.Type()) {
					return true
				}
			}
		}
		n = s
	}
	return false
}

func within(n, of ast.Node) bool { return n.Pos() >= of.Pos() && n.End() <= of.End() }

// loop is the innermost loop n is in, in its function.
func (c *checker) loop(n ast.Node) ast.Node {
	for p := c.parents[n]; p != nil; p = c.parents[p] {
		switch p.(type) {
		case *ast.ForStmt, *ast.RangeStmt:
			return p
		case *ast.FuncLit, *ast.FuncDecl:
			return nil
		}
	}
	return nil
}

// loops reports whether n is in a loop that does not declare the variable
// at decl afresh each turn.
func (c *checker) loops(n ast.Node, decl token.Pos) bool {
	l := c.loop(n)
	return l != nil && !(decl >= l.Pos() && decl < l.End())
}

// setFirst reports whether x is given a new value in the loop round n
// before n in each turn, so that none is held from one to the next.
func (c *checker) setFirst(x *variable, n ast.Node) bool {
	l := c.loop(n)
	for _, d := range x.defs {
		if within(d, l) && d.End() <= n.Pos() {
			return true
		}
	}
	return false
}

// reaches reports whether use may run after the call: later in the text and
// not in another branch or past a way out, or in a loop round both that does
// not declare the variable afresh.
func (c *checker) reaches(call, use ast.Node, decl token.Pos) bool {
	if use.Pos() >= call.Pos() && use.End() <= call.End() {
		return false // the call's own operands
	}
	chain := map[ast.Node]ast.Node{} // an ancestor of the call: its child on the way
	for n, last := call, ast.Node(nil); n != nil; n = c.parents[n] {
		chain[n] = last
		last = n
	}
	var lca, below ast.Node = use, nil
	for ; lca != nil; lca = c.parents[lca] {
		if _, ok := chain[lca]; ok {
			break
		}
		below = lca
	}
	for n := lca; n != nil; n = c.parents[n] {
		var body *ast.BlockStmt
		switch s := n.(type) {
		case *ast.ForStmt:
			body = s.Body
		case *ast.RangeStmt:
			body = s.Body
		case *ast.FuncLit, *ast.FuncDecl:
			n = nil
		}
		if n == nil {
			break
		}
		if body != nil && !(decl >= body.Pos() && decl < body.End()) && !c.leaves(call, n) {
			return true
		}
	}
	if use.Pos() < call.Pos() {
		return false
	}
	switch s := lca.(type) {
	case *ast.IfStmt:
		if chain[lca] == ast.Node(s.Body) && below == s.Else {
			return false
		}
	case *ast.BlockStmt:
		// Clauses of one switch or select.
		if _, ok := below.(*ast.CaseClause); ok && chain[lca] != below {
			return false
		}
		if _, ok := below.(*ast.CommClause); ok && chain[lca] != below {
			return false
		}
	}
	return !c.leaves(call, lca)
}

// leaves reports whether the code after n always leaves the function, or the
// loop, before it comes to the end of a block below to.
func (c *checker) leaves(n, to ast.Node) bool {
	for m := n; m != nil && m != to; m = c.parents[m] {
		var list []ast.Stmt
		p := c.parents[m]
		switch s := p.(type) {
		case *ast.BlockStmt:
			list = s.List
		case *ast.CaseClause:
			list = s.Body
		case *ast.CommClause:
			list = s.Body
		}
		if list == nil || p == to {
			continue
		}
		switch s := list[len(list)-1].(type) {
		case *ast.ReturnStmt:
			return true
		case *ast.BranchStmt:
			if s.Tok != token.CONTINUE {
				if _, ok := to.(*ast.ForStmt); ok || s.Tok == token.GOTO {
					return s.Tok != token.GOTO
				}
				if _, ok := to.(*ast.RangeStmt); ok {
					return true
				}
			}
		case *ast.ExprStmt:
			if x, ok := s.X.(*ast.CallExpr); ok {
				if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "panic" {
					return true
				}
			}
		}
	}
	return false
}

// replaced reports whether x is given a new value on every way from the call to
// the use: by a statement before the use that the call does not come after without
// going round to it, or by the one that gives x what the call itself gives.
func (c *checker) replaced(x *variable, call, use ast.Node) bool {
	return slices.ContainsFunc(x.defs, func(d ast.Node) bool {
		if s, ok := d.(*ast.AssignStmt); ok && len(s.Rhs) == 1 && ast.Node(unparen(s.Rhs[0])) == call && !within(use, d) {
			return slices.ContainsFunc(s.Lhs, func(l ast.Expr) bool {
				id, ok := unparen(l).(*ast.Ident)
				return ok && c.object(id) == types.Object(x.v)
			})
		}
		if call.Pos() >= d.Pos() && call.Pos() < use.Pos() || !c.renews(x, d, use) {
			return false
		}
		if call.Pos() < use.Pos() {
			return true
		}
		// By a loop round both, the innermost: is d in it?
		l := c.loop(use)
		for l != nil && !within(call, l) {
			l = c.loop(l)
		}
		return l != nil && within(d, l)
	})
}

// filledFor reports whether the use, in a literal that is an operand of the call
// s, has what the literal itself put in x, with no call between that may collect.
func (c *checker) filledFor(x *variable, s *callSite, use ast.Node) bool {
	lit := c.literal(use)
	if lit == nil || !within(lit, s.expr) {
		return false
	}
	return slices.ContainsFunc(x.defs, func(d ast.Node) bool {
		if c.literal(d) != lit || !c.renews(x, d, use) {
			return false
		}
		if l := c.loop(use); l != nil && !within(d, l) {
			return false
		}
		return !slices.ContainsFunc(c.byLit[lit].calls, func(t *callSite) bool {
			return t.collects() && t.expr.Pos() >= d.End() && t.expr.End() <= use.Pos()
		})
	})
}

// literal is the innermost function literal n is in, or nil.
func (c *checker) literal(n ast.Node) *ast.FuncLit {
	for n = c.parents[n]; n != nil; n = c.parents[n] {
		if l, ok := n.(*ast.FuncLit); ok {
			return l
		}
	}
	return nil
}

// renews reports whether d gives x a value that has nothing of the one before, and
// is a statement before the use in a block round it, of the same function.
func (c *checker) renews(x *variable, d, use ast.Node) bool {
	s, ok := d.(*ast.AssignStmt)
	if !ok || s.Tok != token.ASSIGN && s.Tok != token.DEFINE || d.End() > use.Pos() || c.literal(d) != c.literal(use) {
		return false
	}
	switch b := c.parents[d].(type) {
	case *ast.BlockStmt, *ast.CaseClause, *ast.CommClause:
		if !within(use, b) {
			return false
		}
	default:
		return false
	}
	return !c.named(x.v, s.Rhs)
}

// named reports whether v is named in one of l.
func (c *checker) named(v *types.Var, l []ast.Expr) (is bool) {
	for _, r := range l {
		ast.Inspect(r, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			is = is || ok && c.object(id) == types.Object(v)
			return true
		})
	}
	return is
}

// refills is the array all of whose elements s assigns, by constant indexes, or nil.
func (c *checker) refills(s *ast.AssignStmt) *types.Var {
	var v *types.Var
	seen := map[string]bool{}
	for _, l := range s.Lhs {
		i, ok := unparen(l).(*ast.IndexExpr)
		if !ok {
			return nil
		}
		id, ok := unparen(i.X).(*ast.Ident)
		n := c.info.Types[i.Index].Value
		if !ok || n == nil {
			return nil
		}
		u, _ := c.object(id).(*types.Var)
		if u == nil || v != nil && u != v {
			return nil
		}
		v = u
		seen[n.ExactString()] = true
	}
	if v == nil || len(s.Lhs) != len(s.Rhs) {
		return nil
	}
	if a, ok := v.Type().Underlying().(*types.Array); !ok || a.Len() != int64(len(seen)) {
		return nil
	}
	return v
}

// over is the first call that may collect while x is still to be used, or nil.
func (c *checker) over(f *fn, x *variable, param bool) *callSite {
	fails := types.Identical(x.v.Type(), errorType)
	for _, s := range f.calls {
		if !s.collects() || !param && x.decl > s.expr.End() || fails && !c.whereSet(s.expr, x.v) || c.rootedIn(s, x.v) {
			continue
		}
		set := param
		for _, d := range x.fills {
			set = set || !within(s.expr, d) && c.reaches(d, s.expr, x.decl)
		}
		for _, d := range x.defs {
			if within(s.expr, d) && c.loops(d, x.decl) || !within(s.expr, d) && c.reaches(d, s.expr, x.decl) || c.inLiteral(d, s.expr) {
				set = true
				break
			}
		}
		if !set {
			continue
		}
		if s.deferred {
			// It runs as f ends: what is held over it is what a call deferred before it uses.
			for _, u := range x.uses {
				if d := c.deferral(u); d != nil && d.End() < s.expr.Pos() {
					return s
				}
			}
			continue
		}
		for _, u := range x.uses {
			if within(u, s.expr) && c.filledFor(x, s, u) {
				continue
			}
			if d := c.deferral(u); d != nil && (d.End() < s.expr.Pos() || c.loops(s.expr, d.Pos())) {
				return s // used as f ends
			}
			if within(u, s.expr) {
				// An operand: held while the callee holds it, or for the
				// next turn's call.
				if c.heldBy(s, u) || c.loops(s.expr, x.decl) && !c.leaves(s.expr, c.loop(s.expr)) && !c.setFirst(x, s.expr) {
					return s
				}
				continue
			}
			if c.reaches(s.expr, u, x.decl) && !c.replaced(x, s.expr, u) {
				return s
			}
		}
	}
	return nil
}

// An endHeld is a result that a return statement gives before the deferred call s.
type endHeld struct {
	e ast.Expr
	s *callSite
}

// entryEnds are what ends an entry, where the outermost collects what the host let go of:
// under no function of the script's (Runtime.entrySafepoint, of the rules' cut), but
// before the entry's own results are the caller's.
var entryEnds = set("EntryGuard.Exit", "EntryGuard.ExitTo")

// givenOver are f's results with a reference, which nothing but the function returning has
// while a call it deferred collects.
func (c *checker) givenOver(f *fn, vars map[*types.Var]*variable) []endHeld {
	var l []endHeld
	for _, s := range f.calls {
		if !s.deferred || !s.collects() && !entryEnds[c.callee(s.expr)] {
			continue
		}
		ast.Inspect(f.body(), func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.ReturnStmt:
				if x.Pos() < s.expr.Pos() && !c.loops(s.expr, f.body().Pos()) {
					return false
				}
				for _, e := range x.Results {
					t := c.info.Types[e].Type
					if _, ok := c.notes[c.at(e.Pos())]; ok || t == nil || c.words && (!c.keepsFar(t) || c.payload(t)) || !c.keepsAny(t) || c.safeExpr(f, vars, e) {
						continue
					}
					l = append(l, endHeld{e, s})
				}
			}
			return true
		})
	}
	return l
}

// deferral is the defer statement n stands in, of the function whose own statement that
// is, or nil: what a deferred call is given, or the literal called uses, is kept to the end.
func (c *checker) deferral(n ast.Node) *ast.DeferStmt {
	for p := c.parents[n]; p != nil; p = c.parents[p] {
		switch d := p.(type) {
		case *ast.DeferStmt:
			return d
		case *ast.FuncDecl:
			return nil
		}
	}
	return nil
}

// rootedIn reports whether the call s is given v whole, and each of its callees
// roots what it is given there first of all, before a call of its own that may
// collect: a collection in s finds it.
func (c *checker) rootedIn(s *callSite, v *types.Var) bool {
	for i, a := range c.operands(s.expr) {
		if a == nil || len(s.to) == 0 {
			continue
		}
		if id, ok := unparen(a).(*ast.Ident); !ok || c.object(id) != types.Object(v) {
			continue
		}
		i--
		return !slices.ContainsFunc(s.to, func(f *fn) bool {
			for j, p := range f.all() {
				if j == i {
					return f.body() == nil || !c.pinsFirst(f, p)
				}
			}
			return true
		})
	}
	return false
}

// pinsFirst reports whether f gives v to a function that roots it (pins) in a
// statement of its body's own, with no call before it that may collect.
func (c *checker) pinsFirst(f *fn, v *types.Var) bool {
	for _, st := range f.body().List {
		e, ok := st.(*ast.ExprStmt)
		if !ok {
			continue
		}
		x, ok := unparen(e.X).(*ast.CallExpr)
		if !ok || !c.pins[c.callee(x)] {
			continue
		}
		named := false
		for _, a := range x.Args {
			ast.Inspect(a, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				named = named || ok && c.info.Uses[id] == types.Object(v)
				return true
			})
		}
		if named {
			return !slices.ContainsFunc(f.calls, func(s *callSite) bool { return s.collects() && s.expr.Pos() < x.Pos() })
		}
	}
	return false
}

// inLiteral reports whether n stands in a function literal that call is
// given: the callee may run it, and collect after that.
func (c *checker) inLiteral(n ast.Node, call *ast.CallExpr) bool {
	for p := n; p != nil && p != ast.Node(call); p = c.parents[p] {
		if _, ok := p.(*ast.FuncLit); ok {
			return within(p, call)
		}
	}
	return false
}

var errorType = types.Universe.Lookup("error").Type()

// whereSet reports whether n stands where err is known not to be nil. An
// error that is nil holds nothing, and no other is held where it is not
// asked for.
func (c *checker) whereSet(n ast.Node, err *types.Var) bool {
	for p := c.parents[n]; p != nil; n, p = p, c.parents[p] {
		i, ok := p.(*ast.IfStmt)
		if !ok {
			continue
		}
		op := token.NEQ
		if n == i.Else {
			op = token.EQL
		} else if n != ast.Node(i.Body) {
			continue
		}
		found := false
		ast.Inspect(i.Cond, func(m ast.Node) bool {
			if b, ok := m.(*ast.BinaryExpr); ok && b.Op == op && c.root(b.X) == err {
				found = true
			}
			return true
		})
		if found {
			return true
		}
	}
	return false
}

// receiver is what the call's method is called on, or nil.
func (g *graph) receiver(x *ast.CallExpr) ast.Expr {
	s, ok := unparen(x.Fun).(*ast.SelectorExpr)
	if !ok {
		return nil
	}
	if sel := g.info.Selections[s]; sel == nil || sel.Kind() != types.MethodVal {
		return nil
	}
	return s.X
}

// heldBy reports whether the call's callee, or a literal it is given, may
// use the operand u stands in after a collection of its own.
func (c *checker) heldBy(s *callSite, u ast.Node) bool {
	for i, a := range c.operands(s.expr) {
		i--
		if a == nil || u.Pos() < a.Pos() || u.End() > a.End() {
			continue
		}
		if _, ok := unparen(a).(*ast.FuncLit); ok {
			return true
		}
		// The value itself, or a part of it that points into it.
		if !c.keepsFar(c.info.Types[a].Type) || c.consumed(u, a) {
			return false
		}
		for _, t := range s.to {
			j := i
			if t.sig != nil && t.sig.Variadic() {
				j = min(j, t.sig.Params().Len()-1)
			}
			if t.held[j] {
				return true
			}
		}
	}
	return false
}

// consumed reports whether u stands in a's call of another function, which
// is over before a's own call and gives nothing that points to memory of Go's.
func (c *checker) consumed(u, a ast.Node) bool {
	for p := c.parents[u]; p != nil && within(p, a); p = c.parents[p] {
		x, ok := p.(*ast.CallExpr)
		if ok && !c.info.Types[x.Fun].IsType() && !c.keepsFar(c.info.Types[ast.Expr(x)].Type) {
			return true
		}
	}
	return false
}

func (c *checker) keepsFar(t types.Type) bool {
	if t == nil {
		return false
	}
	_, far := c.kept(t)
	return far
}

// params finds, to a fixed point, the parameters each function uses after a
// collection and does not root itself: those its caller must keep.
func (c *checker) params(vars map[*fn]map[*types.Var]*variable) {
	for changed := true; changed; {
		changed = false
		for _, f := range c.fns {
			for i, v := range f.all() {
				x := vars[f][v]
				if _, ok := c.notes[c.at(v.Pos())]; ok {
					continue
				}
				if f.held[i] || x == nil || x.pinned || !c.keepsFar(v.Type()) || c.payload(v.Type()) || f.native() && i == 2 {
					continue
				}
				if s := c.over(f, x, true); s != nil {
					if f.held == nil {
						f.held, f.first = map[int]bool{}, map[int]heldOver{}
					}
					g, j := c.passed(s, x)
					f.held[i], f.first[i], changed = true, heldOver{s, g, j}, true
				}
			}
		}
	}
}

// A heldOver is the call a parameter was first found held over, and where it
// is an operand of that call's, which callee holds it, and as which of its own.
type heldOver struct {
	call *callSite
	by   *fn
	as   int
}

// native reports whether f is a built-in: whoever calls one keeps its
// arguments on the value stack (callNative).
func (f *fn) native() bool {
	if f.sig == nil || f.sig.Params().Len() != 3 || f.sig.Results().Len() != 2 {
		return false
	}
	p := f.sig.Params()
	s, ok := p.At(2).Type().(*types.Slice)
	return ok && typeName(p.At(0).Type()) == "Runtime" && typeName(p.At(1).Type()) == "Value" && typeName(s.Elem()) == "Value"
}

// asked reports whether f is of the code that is checked: of the packages
// outside, if there are some, whose calls lead into the other.
func (c *checker) asked(f *fn) bool { return len(c.pkgs) == 1 || f.pkg != c.pkg }

// check lists what is in Go's heap, and with words off in a local variable
// too, over a call that may collect.
func check(p *pkgInfo, r rules) []held {
	c, vars, done := checked(p, r)
	defer done()
	var out []held
	for _, f := range c.fns {
		if !f.mayCollect() || f.body() == nil || !c.asked(f) {
			continue
		}
		for v, x := range vars[f] {
			if v.Pos() < f.body().Pos() || v.Pos() > f.body().End() || x.pinned {
				continue // a parameter, or an outer function's
			}
			if l := c.litAt(f, v.Pos()); l != f {
				continue
			}
			if _, ok := p.notes[p.at(v.Pos())]; ok {
				continue
			}
			own, far := c.kept(v.Type())
			far = far || x.boxed
			switch {
			case c.payload(v.Type()):
				// Its owner's: the owner is what must be kept, but where
				// it is made here, before it is an object's.
				if r.words && (len(x.mades) == 0 || c.parts[c.typeName(v.Type())] || !c.anyOnHeap(x.mades)) {
					continue
				}
			case far:
				if r.words && c.onStack(vars[f], x) {
					continue // made here, and on the stack
				}
			case own:
				if r.words && !p.movedAt[p.at(v.Pos())+" "+v.Name()] {
					continue
				}
			default:
				continue
			}
			if c.safeVar(f, vars[f], v) {
				continue
			}
			if s := c.over(f, x, false); s != nil {
				q := p.fset.Position(v.Pos())
				out = append(out, held{file: base(q.Filename), fn: f.name, name: v.Name(),
					typ: types.TypeString(v.Type(), func(*types.Package) string { return "" }), pos: v.Pos(), call: s, path: s.reach()})
			}
		}
		for _, g := range c.givenOver(f, vars[f]) {
			q := p.fset.Position(g.e.Pos())
			out = append(out, held{file: base(q.Filename), fn: f.name, name: "result " + types.ExprString(g.e),
				typ: types.TypeString(c.info.Types[g.e].Type, func(*types.Package) string { return "" }), pos: g.e.Pos(), call: g.s, path: g.s.reach()})
		}
	}
	for _, f := range c.fns {
		if !c.asked(f) {
			continue
		}
		if f.mayCollect() && f.body() != nil {
			out = c.temporaries(f, vars[f], out)
		}
		if f.lit != nil {
			out = c.captures(f, vars, out)
		}
		if f.body() != nil {
			out = c.methodValues(f, vars[f], out)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].pos < out[j].pos })
	return out
}

// temporaries adds what f makes for a call alone, a literal among its
// operands or its receiver, that the callee uses past a collection and
// leaves its caller to keep.
func (c *checker) temporaries(f *fn, vars map[*types.Var]*variable, out []held) []held {
	for _, s := range f.calls {
		if !s.collects() {
			continue
		}
		for i, a := range c.operands(s.expr) {
			l := a
			if l == nil {
				continue
			}
			l = unparen(l)
			if u, ok := l.(*ast.UnaryExpr); ok && u.Op == token.AND {
				l = unparen(u.X)
			}
			if _, ok := l.(*ast.CompositeLit); !ok || !c.keepsAny(c.info.Types[l].Type) || c.rules.words && !c.heapAt[c.at(a.Pos())] {
				continue
			}
			held1 := false
			for _, t := range s.to {
				held1 = held1 || t.held[min(i-1, max(len(t.params)-1, -1))]
			}
			if _, ok := c.notes[c.at(a.Pos())]; ok || !held1 || c.safeExpr(f, vars, l) {
				continue
			}
			q := c.fset.Position(a.Pos())
			out = append(out, held{file: base(q.Filename), fn: f.name, name: "literal", pos: a.Pos(), call: s, path: s.reach(),
				typ: types.TypeString(c.info.Types[l].Type, func(*types.Package) string { return "" })})
		}
	}
	return out
}

// hasInterface reports whether a value of type t has interfaces that are not
// errors, in itself or in memory it points to.
func (c *checker) hasInterface(t types.Type, depth int) bool {
	if depth > 6 || types.Identical(t, errorType) {
		return false
	}
	switch u := t.Underlying().(type) {
	case *types.Interface:
		_, param := types.Unalias(t).(*types.TypeParam)
		return !param
	case *types.Slice:
		return c.hasInterface(u.Elem(), depth+1)
	case *types.Array:
		return c.hasInterface(u.Elem(), depth+1)
	case *types.Map:
		return c.hasInterface(u.Elem(), depth+1) || c.hasInterface(u.Key(), depth+1)
	case *types.Chan:
		return c.hasInterface(u.Elem(), depth+1)
	}
	return false
}

// methodValues adds the references that a method's value in Go's heap has: v's,
// of a v.f that is not called.
func (c *checker) methodValues(f *fn, vars map[*types.Var]*variable, out []held) []held {
	called := map[ast.Expr]bool{}
	ast.Inspect(f.body(), func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			called[unparen(x.Fun)] = true
		case *ast.SelectorExpr:
			sel := c.info.Selections[x]
			if sel == nil || sel.Kind() != types.MethodVal || called[x] || !c.heapAt[c.at(x.Pos())] {
				return true
			}
			t := c.info.Types[x.X].Type
			if _, ok := c.notes[c.at(x.Pos())]; ok || !c.keepsAny(t) || c.payload(t) || c.safeExpr(f, vars, x.X) {
				return true
			}
			out = append(out, held{file: base(c.fset.Position(x.Pos()).Filename), fn: f.name, name: types.ExprString(x.X), pos: x.Pos(),
				typ: types.TypeString(t, func(*types.Package) string { return "" }), path: "a method's value in Go's heap has it"})
		}
		return true
	})
	return out
}

// captures adds the references a function literal in Go's heap has captured.
// It runs, or is dropped, when whoever has it says: nothing the check sees
// holds them until then but a pin.
func (c *checker) captures(f *fn, vars map[*fn]map[*types.Var]*variable, out []held) []held {
	if _, ok := c.notes[c.at(f.lit.Pos())]; ok || !c.heapAt[c.at(f.lit.Pos())] {
		return out
	}
	for v := range vars[f] {
		if v.Pos() >= f.lit.Pos() && v.Pos() < f.lit.End() || !c.keepsAny(v.Type()) || c.payload(v.Type()) {
			continue
		}
		if _, ok := c.notes[c.at(v.Pos())]; ok {
			continue
		}
		of := f.outer // whose variable it is
		for ; of.outer != nil && !(of.lit.Pos() <= v.Pos() && v.Pos() < of.lit.End()); of = of.outer {
		}
		if x := vars[of][v]; x == nil || x.pinned || !isParam(of, v) && c.safeVar(of, vars[of], v) {
			continue
		}
		out = append(out, held{file: base(c.fset.Position(f.lit.Pos()).Filename), fn: f.name, name: v.Name(), pos: f.lit.Pos(),
			typ: types.TypeString(v.Type(), func(*types.Package) string { return "" }), path: "a function in Go's heap has it"})
	}
	return out
}

func isParam(f *fn, v *types.Var) bool {
	for _, p := range f.all() {
		if p == v {
			return true
		}
	}
	return false
}

func (c *checker) anyOnHeap(es []ast.Expr) bool {
	for _, e := range es {
		if c.heapAt[c.at(e.Pos())] || c.sizedLate(e) {
			return true
		}
	}
	return false
}

// sizedLate reports whether e makes a slice of a size known only as it runs, a
// map, or a channel. A channel has its values in Go's heap always. Of the others
// the compiler says that they do not escape where none but the function has them,
// and yet the slice lies in Go's heap but for a size of 32 bytes at most, and so
// does what a map has past its first few entries.
func (c *checker) sizedLate(e ast.Expr) bool {
	e = unparen(e)
	t := c.info.Types[e].Type
	if t == nil {
		return false
	}
	switch t.Underlying().(type) {
	case *types.Map, *types.Chan:
		return true
	}
	x, ok := e.(*ast.CallExpr)
	if !ok || c.callee(x) != "make" {
		return false
	}
	for _, a := range x.Args[1:] {
		if c.info.Types[a].Value == nil {
			return true
		}
	}
	return false
}

// onStack reports whether all that x points to is made here, on the
// goroutine's stack, what is put in it included. Of an error put in it
// its own variable is asked.
func (c *checker) onStack(vars map[*types.Var]*variable, x *variable) bool {
	if x.grown || x.boxed || len(x.mades) == 0 || len(x.mades) != len(x.defs) || c.anyOnHeap(x.mades) {
		return false
	}
	if x.busy {
		return true
	}
	x.busy = true
	defer func() { x.busy = false }()
	for _, e := range x.stores {
		if kv, ok := e.(*ast.KeyValueExpr); ok {
			e = kv.Value
		}
		t := c.info.Types[e].Type
		if c.zero(e) || !c.keepsFar(t) || types.Identical(t, errorType) || slices.Contains(x.mades, e) {
			continue
		}
		if y := vars[c.root(e)]; y == nil || y != x && !c.onStack(vars, y) {
			return false
		}
	}
	return true
}

// litAt is the innermost function of f's literals round pos, or f.
func (c *checker) litAt(f *fn, pos token.Pos) *fn {
	in := f
	ast.Inspect(f.body(), func(n ast.Node) bool {
		if l, ok := n.(*ast.FuncLit); ok && l.Pos() <= pos && pos <= l.End() {
			in = c.byLit[l]
		}
		return true
	})
	return in
}

func (s *callSite) reach() string {
	if s.sink != "" {
		return s.sink
	}
	for _, t := range s.to {
		if t.why != "" {
			return path(t)
		}
	}
	return ""
}

func base(p string) string { return p[strings.LastIndexAny(p, `/\`)+1:] }

func (h *held) String(p *pkgInfo) string {
	if h.call == nil {
		return fmt.Sprintf("%s: %s: %s (%s) is held: %s", p.fset.Position(h.pos), h.fn, h.name, h.typ, h.path)
	}
	return fmt.Sprintf("%s: %s: %s (%s) is held over %s: %s", p.fset.Position(h.pos), h.fn, h.name, h.typ, p.at(h.call.expr.Pos()), h.path)
}

// newChecker is the checker of g, linked for r's sinks and cuts (checked).
func newChecker(g *graph, r rules) (*checker, map[*fn]map[*types.Var]*variable) {
	c := &checker{graph: g, rules: r, parents: parentsOf(g.pkgInfo), memo: map[types.Type][2]bool{}}
	c.setArgs()
	c.setRawErrors()
	vars := map[*fn]map[*types.Var]*variable{}
	for _, f := range c.fns {
		if f.body() != nil {
			vars[f] = c.variables(f)
		}
	}
	c.fillers(vars)
	c.params(vars)
	return c, vars
}

// fillers finds, to a fixed point, the parameters into whose memory a function puts a
// reference: what a caller has made and put nothing in has one after the call.
func (c *checker) fillers(vars map[*fn]map[*types.Var]*variable) {
	for changed := true; changed; {
		changed = false
		for _, f := range c.fns {
			for i, v := range f.all() {
				x := vars[f][v]
				if f.fills[i] || x == nil || x.pinned || !c.keepsFar(v.Type()) || c.payload(v.Type()) {
					continue
				}
				puts := len(x.fills) != 0 && slices.ContainsFunc(x.stores, func(e ast.Expr) bool {
					return !c.zero(e) && c.keepsAny(c.info.Types[e].Type)
				})
				if puts || c.filled(f, x) {
					if f.fills == nil {
						f.fills = map[int]bool{}
					}
					f.fills[i], changed = true, true
				}
			}
		}
	}
}

// filled reports whether f gives x to a function that puts a reference in its memory.
func (c *checker) filled(f *fn, x *variable) bool {
	for _, s := range f.calls {
		for i, a := range c.operands(s.expr) {
			if a == nil || c.root(a) != x.v || !c.keepsFar(c.info.Types[a].Type) {
				continue
			}
			for _, t := range s.to {
				j := i - 1
				if t.sig != nil && t.sig.Variadic() {
					j = min(j, t.sig.Params().Len()-1)
				}
				if t.fills[j] {
					return true
				}
			}
		}
	}
	return false
}

// passed is the callee that holds x, an operand of its, and as which of its
// parameters.
func (c *checker) passed(s *callSite, x *variable) (*fn, int) {
	for _, u := range x.uses {
		if !within(u, s.expr) || !c.heldBy(s, u) {
			continue
		}
		for i, a := range c.operands(s.expr) {
			if a == nil || !within(u, a) {
				continue
			}
			for _, t := range s.to {
				if t.held[i-1] {
					return t, i - 1
				}
			}
		}
	}
	return nil, 0
}

// heldParams says for each parameter of the functions of a name over which
// call it holds what its caller must keep.
func heldParams(p *pkgInfo, r rules, name string) (out []string) {
	c, _, done := checked(p, r)
	defer done()
	for _, f := range c.fns {
		if f.name != name {
			continue
		}
		for i, v := range f.all() {
			for f, i, v := f, i, v; ; {
				if !f.held[i] {
					break
				}
				o := f.first[i]
				out = append(out, fmt.Sprintf("%s: %s over %s: %s", f.name, v.Name(), p.at(o.call.expr.Pos()), o.call.reach()))
				// Where it is passed on: by whom it is held there.
				if o.by == nil {
					break
				}
				f, i, v = o.by, o.as, o.by.all()[o.as]
			}
		}
	}
	return
}

// setRawErrors finds the functions whose errors may be what a script threw as p has it (a
// Thrown), by which the value thrown is named with no root: those that make one, that
// return what such a function gave, by itself or in an error of their own, or that return
// an error which such a one was assigned to.
func (c *checker) setRawErrors() {
	c.rawErrors, c.passes = map[*fn]bool{}, map[*fn]bool{}
	fields := map[types.Object]bool{} // and the variables of packages, that have one
	all := map[types.Object]bool{}    // and those of functions
	thrown := func(t types.Type) bool {
		p, ok := t.(*types.Pointer)
		return ok && typeName(p) == "Thrown"
	}
	// raw: e is such an error, or has one of from in it.
	var raw func(e ast.Expr, from map[types.Object]bool) bool
	raw = func(e ast.Expr, from map[types.Object]bool) bool {
		if t := c.info.Types[e].Type; t != nil && thrown(t) {
			return true
		}
		x, ok := unparen(e).(*ast.CallExpr)
		if !ok {
			o := c.object(e)
			if v, ok := o.(*types.Var); ok && from[o] {
				if was := c.lastSet(v, e.Pos()); was != nil {
					return raw(was, from)
				}
			}
			return from[o] || fields[o]
		}
		if errorsWrapped[c.callee(x)] || errorsWrapped[types.ExprString(x.Fun)] {
			return false
		}
		s := c.byCall[x]
		if s == nil {
			return false
		}
		given := func() bool {
			return slices.ContainsFunc(x.Args, func(a ast.Expr) bool { return raw(a, from) })
		}
		if f, ok := c.object(x.Fun).(*types.Func); ok && len(c.methods(f)) == 0 {
			return given() // another package's, which has it in its own
		}
		for _, f := range s.to {
			if c.rawErrors[f] || c.passes[f] && given() {
				return true
			}
		}
		return false
	}
	errorOf := func(o types.Object) bool { return o != nil && types.Identical(o.Type(), errorType) }
	// A step is a statement of a function's that may hand such an error on, in their
	// order: an assignment of e to the variable to, or a return, of e or, without one,
	// of the results' variables.
	type step struct {
		to types.Object
		e  ast.Expr
	}
	steps := map[*fn][]step{}
	for _, f := range c.fns {
		if f.body() == nil {
			continue
		}
		var l []step
		var in func(n ast.Node, lit bool)
		in = func(n ast.Node, lit bool) {
			ast.Inspect(n, func(n ast.Node) bool {
				switch s := n.(type) {
				case *ast.FuncLit:
					in(s.Body, true) // what it assigns is f's
					return false
				case *ast.AssignStmt:
					for i, to := range s.Lhs {
						if o := c.object(to); errorOf(o) {
							l = append(l, step{o, s.Rhs[min(i, len(s.Rhs)-1)]})
						}
					}
				case *ast.ReturnStmt:
					if lit {
						break
					}
					for _, r := range s.Results {
						t := c.info.Types[r].Type
						if _, many := t.(*types.Tuple); t != nil && (many || types.Identical(t, errorType) || thrown(t)) {
							l = append(l, step{nil, r})
						}
					}
					if len(s.Results) == 0 {
						l = append(l, step{})
					}
				}
				return true
			})
		}
		in(f.body(), false)
		steps[f] = l
	}
	// gives reports whether f returns one of from, or what is made of it.
	gives := func(f *fn, from map[types.Object]bool) bool {
		found := false
		for _, s := range steps[f] {
			switch {
			case s.to != nil:
				if raw(s.e, from) {
					from[s.to] = true
				}
			case s.e != nil:
				found = found || raw(s.e, from)
			default:
				for v := range f.sig.Results().Variables() {
					found = found || from[v]
				}
			}
		}
		return found
	}
	for changed := true; changed; {
		changed = false
		for _, f := range c.fns {
			if f.body() == nil {
				continue
			}
			from := map[types.Object]bool{}
			if gives(f, from) && !c.rawErrors[f] {
				c.rawErrors[f], changed = true, true
			}
			for o := range from {
				all[o] = true
				if v, ok := o.(*types.Var); ok && (v.IsField() || c.global(v)) && !fields[o] {
					fields[o], changed = true, true
				}
			}
			given := map[types.Object]bool{}
			for _, v := range f.params {
				if errorOf(v) {
					given[v] = true
				}
			}
			if !c.passes[f] && !c.rawErrors[f] && len(given) != 0 && gives(f, given) {
				c.passes[f], changed = true, true
			}
		}
	}
	c.raw = func(e ast.Expr) bool {
		switch x := unparen(e).(type) {
		case *ast.Ident, *ast.SelectorExpr:
			v, ok := c.object(x).(*types.Var)
			return !ok || c.paramOf[v] != nil || raw(x, all)
		case *ast.CallExpr:
			return raw(x, all)
		}
		return true
	}
}

// lastSet is what v was assigned last wherever control comes to at, where one assignment
// tells: the last before at, which every way there has made. It is nil where none does.
func (c *checker) lastSet(v *types.Var, at token.Pos) ast.Expr {
	k := setAt{v, at}
	from, ok := c.lastSets[k]
	if !ok {
		from = c.findLastSet(v, at)
		if c.lastSets == nil {
			c.lastSets = map[setAt]ast.Expr{}
		}
		c.lastSets[k] = from
	}
	return from
}

// A setAt is what lastSet is asked: of which variable, and where.
type setAt struct {
	v  *types.Var
	at token.Pos
}

func (c *checker) findLastSet(v *types.Var, at token.Pos) (from ast.Expr) {
	i := slices.IndexFunc(c.fns, func(f *fn) bool {
		return f.decl != nil && f.body() != nil && f.body().Pos() <= at && at < f.body().End()
	})
	if i < 0 {
		return nil
	}
	f := c.fns[i]
	var in []ast.Node
	lits := false     // a function in f assigns v, whenever it is called
	var end token.Pos // of what the assignment stands in
	ast.Inspect(f.body(), func(n ast.Node) bool {
		if n == nil {
			in = in[:len(in)-1]
			return true
		}
		if a, ok := n.(*ast.AssignStmt); ok {
			for i, l := range a.Lhs {
				if c.object(l) != v {
					continue
				}
				lits = lits || slices.ContainsFunc(in, func(n ast.Node) bool { _, ok := n.(*ast.FuncLit); return ok })
				if a.End() > at {
					continue
				}
				outer := in[len(in)-1]
				from, end = a.Rhs[min(i, len(a.Rhs)-1)], outer.End()
				if l, ok := outer.(*ast.ForStmt); ok && l.Post == n {
					end = token.NoPos
				}
			}
		}
		in = append(in, n)
		return true
	})
	if lits || end < at {
		return nil
	}
	return from
}

// errorsWrapped are the functions that give the engine's error a root, or none of it:
// what wrapError has in an error of its own is a context's end, which is no exception.
var errorsWrapped = set("quickjs.wrapThrown", "quickjs.Runtime.wrapError", "quickjs.heldThrown", "hostaccess.Held", "given.wrap")

// setArgs finds what the type parameters of the functions and types read are
// given.
func (c *checker) setArgs() {
	c.args = map[*types.TypeParam][]types.Type{}
	give := func(l *types.TypeParamList, a *types.TypeList) {
		for i := range min(l.Len(), a.Len()) {
			c.args[l.At(i)] = append(c.args[l.At(i)], a.At(i))
		}
	}
	for id, in := range c.info.Instances {
		switch o := c.info.Uses[id].(type) {
		case *types.Func:
			give(o.Origin().Type().(*types.Signature).TypeParams(), in.TypeArgs)
		case *types.TypeName:
			if n, ok := o.Type().(*types.Named); ok {
				give(n.Origin().TypeParams(), in.TypeArgs)
			}
		}
	}
}
