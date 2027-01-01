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

// The second rule (docs/engine-heap-design.md, "The write barrier"): a minor
// collection looks into a payload or a record of Go's that is old only where
// a barrier has told of it, so a function that writes a reference into one
// tells the barrier too, with nothing that may collect between the two. What
// it writes into a payload it makes and has given nobody needs none.
//
// The fields such a write goes to are those the payloads' TracePayload and
// the records' TraceRecord read, with what these call.

// A barrierRules says what the check knows of the engine's own names.
type barrierRules struct {
	rules
	// tracers are the methods a collection calls for a payload or a record.
	tracers map[string]bool
	// barriers are the functions that tell the collector of a holder, or
	// attach a payload to one, which tells of it.
	barriers map[string]bool
	// records are types a record number names, which tell of what they hold
	// themselves. No minor collection frees one, but a major one does, and a
	// mark made in steps may have been at who is given one.
	records map[string]bool
	// apart are tracers' functions whose state has another barrier, with a
	// check of its own at each minor collection of the tests.
	apart map[string]bool
	// roots are types every collection looks into whole: the runtime, with
	// the realm that is current, and what is held for good.
	roots map[string]bool
	// passed are the roots that are records, or a part of one. A minor collection
	// passes over what such a type's tracer visits only for the others (PassesSeen,
	// IsMajor), and an open mark that has been at the record learns of a write there
	// by a barrier alone. Of a write that begins at a root newRoots tells it: the
	// functions that note an entry for the next minor collection, which visits those
	// roots.
	passed, newRoots map[string]bool
	// parts are functions tracers call that give what they visit.
	parts map[string]bool
	// makers are the functions whose results are a new object and its new
	// payload.
	makers map[string]bool
	// shares are the fields of what a maker gives in which it has what its caller
	// gave it, and that others may have: for a write into one of these, by what
	// path ever, nothing is new. To give the new object another is a write of its
	// own.
	shares map[string][]string
	// writers are the functions that write into a payload they are given,
	// for which each of their callers tells the barrier.
	writers map[string]bool
	// inside are the methods that give a part of their receiver.
	inside map[string]bool
	// swept are the types whose pointers to records a collection clears where
	// it finds the record dead (SweepRecordWeak), as it ends: no barrier is
	// owed them, whatever else the type has.
	swept map[string]bool
	// except are the writes that need no barrier, each with the reason: by the
	// function and the field that is written, and, of more to one field, the second
	// and so on with its number; told, where it is one that is told of, but not on every
	// way, or late (excused).
	except map[string]string
	// blanks are the functions and variables whose values have no reference.
	blanks map[string]bool
	// current is the field of the runtime that says which realm is current:
	// what is written into that needs no barrier until another is, so that
	// who makes another current tells of both.
	current string
	// tellers are the functions that tell of a holder, by their receivers' names
	// too, and things types a name of which is told of, of any package: the rule
	// of what the JIT keeps has these (names.go).
	tellers, things map[string]bool
	// lists are the functions that list a holder until who called them says it is
	// written, so that all their caller writes after them is told of; keeps those
	// whose result is a part of their first argument, for functions of package
	// slices too; and certain the conditions that say there is something to tell of,
	// in every function or, after its name and a colon, in one.
	lists, keeps, certain map[string]bool
}

type unbarred struct {
	pos       token.Pos
	fn, field string
	call      string // what may collect between the write and the barrier, if one there is
	cond      string // what the barrier alone asks for, where it may not be told
}

type barrierChecker struct {
	*graph
	barrierRules
	traced map[*types.Var]string // each field a tracer reads, and the tracer
	each   map[*types.Var]bool   // and those that it reads for every collection
	// numbers are the traced fields that are plain numbers: a tracer gives them
	// to VisitRecord, and their type says nothing of it.
	numbers map[*types.Var]bool
	memo    map[types.Type]bool
	// asking are the types that holds has come to in this round, and more whether the
	// round has found one that has a reference.
	asking map[types.Type]bool
	more   bool
	// without is where a call lies that is taken for none that tells, for what the
	// rule then finds.
	without [2]token.Pos
	in      string // the function being checked
}

// holds reports whether a value of type t has a reference that a barrier is
// told of: a heap's, in it or in what it points to.
func (c *barrierChecker) holds(t types.Type) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if h, ok := c.memo[t]; ok {
		return h
	}
	// A type may have itself in it, by way of others: that one of these has nothing is
	// known only once none has (checker.kept).
	if c.asking != nil {
		if c.asking[t] {
			return false
		}
		c.asking[t] = true
		h := c.holds1(t)
		if h {
			c.memo[t] = true
			c.more = true
		}
		return h
	}
	for c.more = true; c.more; {
		c.asking, c.more = map[types.Type]bool{}, false
		c.holds(t)
	}
	for t := range c.asking {
		c.memo[t] = c.memo[t]
	}
	c.asking = nil
	return c.memo[t]
}

func (c *barrierChecker) holds1(t types.Type) bool {
	if types.Identical(t, errorType) {
		return true // what a script threw (Thrown)
	}
	if n, ok := t.(*types.Named); ok && n.Obj().Pkg() != nil {
		name := n.Obj().Name()
		switch {
		case c.things[name]:
			return true
		case strings.HasSuffix(n.Obj().Pkg().Path(), "/internal/heap"):
			return name == "Ref" || name == "Value" || name == "TracedRef"
		case name == "Runtime":
			return false
		case c.records[name]:
			// A record's number: a mark in steps finds the record by who has it.
			return true
		case c.refs[name] && (n.Obj().Pkg() == c.pkg || strings.HasSuffix(n.Obj().Pkg().Path(), "/internal/vm")):
			return true
		case n.Obj().Pkg() != c.pkg:
			return false
		}
	}
	switch u := t.Underlying().(type) {
	case *types.Slice:
		return c.holds(u.Elem())
	case *types.Array:
		return c.holds(u.Elem())
	case *types.Pointer:
		return c.holds(u.Elem())
	case *types.Map:
		return c.holds(u.Elem()) || c.holds(u.Key())
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if c.holds(u.Field(i).Type()) {
				return true
			}
		}
	}
	return false
}

// findTraced collects the fields the tracers read, and those of the
// functions they give their Visitor to.
func (c *barrierChecker) findTraced() {
	seen := map[*fn]int{} // 1 where it was gone through for some collections, 2 for each
	var visit func(f *fn, from string, each bool)
	visit = func(f *fn, from string, each bool) {
		as := 1
		if each {
			as = 2
		}
		if seen[f] >= as || f.body() == nil || f.decl != nil && c.apart[f.decl.Name.Name] {
			return
		}
		seen[f] = as
		var some [][2]token.Pos // what runs in some collections
		ast.Inspect(f.body(), func(n ast.Node) bool {
			each := each && n != nil && !slices.ContainsFunc(some, func(p [2]token.Pos) bool { return p[0] <= n.Pos() && n.Pos() < p[1] })
			switch x := n.(type) {
			case *ast.IfStmt:
				if !c.asksWhich(x.Cond) {
					break
				}
				some = append(some, [2]token.Pos{x.Body.Pos(), x.Body.End()})
				if n := len(x.Body.List); n != 0 {
					if _, ok := x.Body.List[n-1].(*ast.ReturnStmt); ok {
						some = append(some, [2]token.Pos{x.End(), f.body().End()})
					}
				}
				if x.Else != nil {
					some = append(some, [2]token.Pos{x.Else.Pos(), x.Else.End()})
				}
			case *ast.SelectorExpr:
				s := c.info.Selections[x]
				if s == nil || s.Kind() != types.FieldVal {
					break
				}
				v := s.Obj().(*types.Var)
				if c.holds(v.Type()) && c.traced[v] == "" && !c.weakly(x, v) {
					c.traced[v] = from
				}
				if each {
					c.each[v] = true
				}
			case *ast.CallExpr:
				if v := c.numbered(x); v != nil && c.traced[v] == "" {
					c.traced[v], c.numbers[v] = from, true
				}
				o, ok := c.object(x.Fun).(*types.Func)
				if !ok || c.byObj[o.Origin()] == nil {
					break
				}
				if g := c.byObj[o.Origin()]; c.parts[g.name] {
					visit(g, from, each)
				}
				sig := o.Type().(*types.Signature)
				for i := 0; i < sig.Params().Len(); i++ {
					if typeName(sig.Params().At(i).Type()) == "Visitor" {
						visit(c.byObj[o.Origin()], from, each)
					}
				}
			}
			return true
		})
	}
	for _, f := range c.fns {
		if f.decl != nil && f.decl.Recv != nil && c.tracers[f.decl.Name.Name] {
			visit(f, f.name, true)
		}
	}
}

// asksWhich reports whether e asks which collection a tracer is called by.
func (c *barrierChecker) asksWhich(e ast.Expr) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		if x, ok := n.(*ast.CallExpr); ok {
			if s, ok := unparen(x.Fun).(*ast.SelectorExpr); ok && (s.Sel.Name == "PassesSeen" || s.Sel.Name == "IsMajor") {
				found = found || typeName(c.info.Types[s.X].Type) == "Visitor"
			}
		}
		return true
	})
	return found
}

// passes reports whether v is a field of a record that is a root, or of a part of
// one, that some collections pass over.
func (c *barrierChecker) passes(v *types.Var) bool {
	if v == nil || c.each[v] {
		return false
	}
	for name := range c.passed {
		if o := c.pkg.Scope().Lookup(name); o != nil {
			if st, ok := o.Type().Underlying().(*types.Struct); ok {
				for i := 0; i < st.NumFields(); i++ {
					if st.Field(i) == v {
						return true
					}
				}
			}
		}
	}
	return false
}

// newKey is the key by which l, of an assignment, puts a reference into a map, or nil.
func (c *barrierChecker) newKey(l ast.Expr) ast.Expr {
	x, ok := unparen(l).(*ast.IndexExpr)
	if !ok {
		return nil
	}
	if m, ok := c.info.Types[x.X].Type.Underlying().(*types.Map); !ok || !c.holds(m.Key()) || c.none(x.Index, "") {
		return nil
	}
	return x.Index
}

// numbered is the field whose value the call x gives to VisitRecord as a
// record's number, or nil: a record's own number (recordID) is its own, and
// whoever has the record is found by that.
func (c *barrierChecker) numbered(x *ast.CallExpr) *types.Var {
	f, ok := unparen(x.Fun).(*ast.SelectorExpr)
	if !ok || f.Sel.Name != "VisitRecord" || len(x.Args) != 2 {
		return nil
	}
	s, ok := unparen(x.Args[1]).(*ast.SelectorExpr)
	if !ok || s.Sel.Name == "recordID" {
		return nil
	}
	v, _ := c.info.Uses[s.Sel].(*types.Var)
	return v
}

// number reports whether e names a field that is a record's number, or one of a
// field's that is a list of them.
func (c *barrierChecker) number(e ast.Expr) bool {
	if x, ok := unparen(e).(*ast.IndexExpr); ok {
		e = x.X
	}
	s, ok := unparen(e).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	v, _ := c.info.Uses[s.Sel].(*types.Var)
	return v != nil && c.numbers[v]
}

// weakly reports whether x, which names the field v, is a pointer to a record
// that a collection clears where the record is dead.
func (c *barrierChecker) weakly(x *ast.SelectorExpr, v *types.Var) bool {
	return c.swept[typeName(c.info.Types[x.X].Type)] && c.records[typeName(v.Type())]
}

// field is the traced field through which e reaches what it names, and the
// variable that begins it; aliases are the local variables that name a part
// of one.
func (c *barrierChecker) field(e ast.Expr, aliases map[types.Object]*types.Var) (f *types.Var, root types.Object) {
	for {
		switch x := unparen(e).(type) {
		case *ast.SelectorExpr:
			if s := c.info.Selections[x]; s != nil && s.Kind() == types.FieldVal && f == nil {
				v := s.Obj().(*types.Var)
				if c.weakly(x, v) {
					return nil, nil
				}
				if c.traced[v] != "" {
					f = v
				} else if t, ok := types.Unalias(c.info.Types[x.X].Type).(*types.Pointer); ok && c.records[typeName(t)] {
					return nil, nil // the record's, and not of whoever has the record
				}
			}
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.SliceExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.CallExpr:
			s, ok := unparen(x.Fun).(*ast.SelectorExpr)
			if !ok || !c.inside[s.Sel.Name] {
				return f, nil
			}
			e = s.X
		case *ast.UnaryExpr:
			if x.Op != token.AND {
				return f, nil
			}
			e = x.X
		case *ast.Ident:
			o := c.object(x)
			if f == nil {
				f = aliases[o]
			}
			return f, o
		default:
			return f, nil
		}
	}
}

// none reports whether e is no reference: nothing, a constant, a part of
// what the field it is written to has already.
func (c *barrierChecker) none(e ast.Expr, to string) bool {
	if tv := c.info.Types[e]; tv.Value != nil || tv.IsNil() {
		return true
	}
	if to != "" && types.ExprString(unparen(e)) == to {
		return true
	}
	switch x := unparen(e).(type) {
	case *ast.Ident:
		if c.blanks[x.Name] {
			return true
		}
	case *ast.SelectorExpr:
		if c.blanks[x.Sel.Name] {
			return true
		}
	case *ast.SliceExpr:
		if x.High != nil && types.ExprString(x.High) == "0" {
			return true
		}
		return types.ExprString(x.X) == to
	case *ast.CompositeLit:
		for _, el := range x.Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok {
				el = kv.Value
			}
			if !c.none(el, "") {
				return false
			}
		}
		return true
	case *ast.UnaryExpr:
		return x.Op == token.AND && c.none(x.X, "")
	case *ast.CallExpr:
		if c.info.Types[x.Fun].IsType() && len(x.Args) == 1 && types.ExprString(x.Fun) == "unsafe.Pointer" {
			return c.none(x.Args[0], "") // what lies there, which the type does not say
		}
		if c.keeps[types.ExprString(x.Fun)] && len(x.Args) > 0 && c.none(x.Args[0], to) {
			return true
		}
		if id, ok := unparen(x.Fun).(*ast.Ident); ok {
			switch id.Name {
			case "make", "new":
				return true
			case "append":
				if c.info.Types[id].IsBuiltin() && types.ExprString(x.Args[0]) == to {
					for _, a := range x.Args[1:] {
						if !c.none(a, "") {
							return false
						}
					}
					return true
				}
			}
			if c.blanks[id.Name] {
				return true
			}
		} else if s, ok := unparen(x.Fun).(*ast.SelectorExpr); ok && c.blanks[s.Sel.Name] {
			return true
		}
	}
	return !c.holds(c.info.Types[e].Type)
}

// inCollection reports whether f runs within a collection, which asks it
// what is live.
func (c *barrierChecker) inCollection(f *fn) bool {
	for _, p := range f.params {
		if s, ok := p.Type().Underlying().(*types.Signature); ok && s.Params().Len() == 1 && s.Results().Len() == 1 && typeName(s.Params().At(0).Type()) == "Ref" {
			return true
		}
	}
	return f.outer != nil && c.inCollection(f.outer)
}

// ObjectBarrier's test stands in place in some functions: RememberOwner(o),
// asked for only where Header(o).Flags has no FlagLogged. untold is the o the
// condition's term e asks that of, or nil.
func (c *barrierChecker) untold(e ast.Expr) ast.Expr {
	b, ok := unparen(e).(*ast.BinaryExpr)
	if !ok || b.Op != token.EQL || c.info.Types[b.Y].Value == nil || c.info.Types[b.Y].Value.ExactString() != "0" {
		return nil
	}
	if b, ok = unparen(b.X).(*ast.BinaryExpr); !ok || b.Op != token.AND || !strings.HasSuffix(types.ExprString(b.Y), "FlagLogged") {
		return nil
	}
	flags, ok := unparen(b.X).(*ast.SelectorExpr)
	if !ok || flags.Sel.Name != "Flags" {
		return nil
	}
	return c.givenTo(flags.X, "Header")
}

// givenTo is the operand of the call e of the method name, of one, or nil.
func (c *barrierChecker) givenTo(e ast.Expr, name string) ast.Expr {
	x, ok := unparen(e).(*ast.CallExpr)
	if !ok || len(x.Args) != 1 {
		return nil
	}
	if o, ok := c.object(x.Fun).(*types.Func); !ok || o.Name() != name {
		return nil
	}
	return x.Args[0]
}

// same reports whether a and b name one variable that is not set in the
// statement in, or are nil.
func (c *barrierChecker) same(a, b ast.Expr, in ast.Node) bool {
	if a == nil || b == nil {
		return false
	}
	x, ok := unparen(a).(*ast.Ident)
	y, ok2 := unparen(b).(*ast.Ident)
	if !ok || !ok2 || c.object(x) == nil || c.object(x) != c.object(y) {
		return false
	}
	set := false
	ast.Inspect(in, func(n ast.Node) bool {
		if s, ok := n.(*ast.AssignStmt); ok {
			for _, l := range s.Lhs {
				id, ok := unparen(l).(*ast.Ident)
				set = set || ok && c.object(id) == c.object(x)
			}
		}
		return true
	})
	return !set
}

// remembers lists the calls of RememberOwner that stand first of all in s's
// body, each of the object s asks to be untold: each is a barrier.
func (c *barrierChecker) remembers(s *ast.IfStmt) (l []*ast.CallExpr) {
	for _, st := range s.Body.List {
		e, ok := st.(*ast.ExprStmt)
		if !ok {
			continue
		}
		if o := c.givenTo(e.X, "RememberOwner"); o != nil {
			for _, t := range terms(s.Cond) {
				if c.same(c.untold(t), o, s.Body) {
					l = append(l, unparen(e.X).(*ast.CallExpr))
				}
			}
		}
	}
	return l
}

// terms are e's terms, which && joins.
func terms(e ast.Expr) []ast.Expr {
	if b, ok := unparen(e).(*ast.BinaryExpr); ok && b.Op == token.LAND {
		return append(terms(b.X), terms(b.Y)...)
	}
	return []ast.Expr{e}
}

func (c *barrierChecker) isBarrier(x *ast.CallExpr) bool {
	if c.leftOut(x) {
		return false
	}
	o, ok := c.object(x.Fun).(*types.Func)
	return ok && c.barriers[o.Name()] || c.among(x, c.tellers)
}

func (c *barrierChecker) leftOut(x *ast.CallExpr) bool {
	return c.without[0] <= x.Pos() && x.Pos() < c.without[1]
}

// among reports whether x calls a function of the package that names has.
func (c *barrierChecker) among(x *ast.CallExpr, names map[string]bool) bool {
	o, ok := c.object(x.Fun).(*types.Func)
	if !ok {
		return false
	}
	f := c.byObj[o.Origin()]
	return f != nil && names[f.name]
}

// isRoot reports whether o is one of the roots, or a local variable that
// names a part of one.
func (c *barrierChecker) isRoot(o types.Object, from map[types.Object]types.Object) bool {
	for i := 0; o != nil && i < 8; i++ {
		if c.roots[typeName(o.Type())] {
			return true
		}
		o = from[o]
	}
	return false
}

// makes reports whether e is a call of one of the makers.
func (c *barrierChecker) makes(e ast.Expr) bool {
	if e == nil {
		return false
	}
	x, ok := unparen(e).(*ast.CallExpr)
	if !ok {
		return false
	}
	o := c.object(x.Fun)
	return o != nil && c.makers[o.Name()]
}

// sharing are the fields of what the maker that e calls gives that are not new.
func (c *barrierChecker) sharing(e ast.Expr) []string {
	if x, ok := unparen(e).(*ast.CallExpr); ok {
		if o := c.object(x.Fun); o != nil {
			return c.shares[o.Name()]
		}
	}
	return nil
}

// shared reports whether e reaches what it names by one of the fields that shares
// has of the variable that begins it, or by a variable that names a part of one
// (its field there is ""): the field itself, or something in it. With
// into, the field itself does not count, which is the variable's own.
func (c *barrierChecker) shared(e ast.Expr, shares map[types.Object][]string, into bool) bool {
	for out := into; ; out = false {
		switch x := unparen(e).(type) {
		case *ast.SelectorExpr:
			if id, ok := unparen(x.X).(*ast.Ident); ok && slices.Contains(shares[c.object(id)], x.Sel.Name) {
				return !out
			}
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.SliceExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.UnaryExpr:
			e = x.X
		case *ast.Ident:
			return slices.Contains(shares[c.object(x)], "")
		default:
			return false
		}
	}
}

// grows reports whether e appends to one of the fields that shares has: where
// there is room, that writes into what others have.
func (c *barrierChecker) grows(e ast.Expr, shares map[types.Object][]string) bool {
	x, ok := unparen(e).(*ast.CallExpr)
	if !ok || len(x.Args) == 0 {
		return false
	}
	id, ok := unparen(x.Fun).(*ast.Ident)
	return ok && id.Name == "append" && c.info.Types[id].IsBuiltin() && c.shared(x.Args[0], shares, false)
}

// local reports whether e is a part of a local variable itself, and not of
// what one points to.
func (c *barrierChecker) local(e ast.Expr) bool {
	for {
		switch x := unparen(e).(type) {
		case *ast.SelectorExpr:
			s := c.info.Selections[x]
			if s == nil || s.Indirect() {
				return false
			}
			e = x.X
		case *ast.IndexExpr:
			if _, ok := c.info.Types[x.X].Type.Underlying().(*types.Array); !ok {
				return false
			}
			e = x.X
		case *ast.Ident:
			o := c.object(x)
			return o != nil && o.Parent() != c.pkg.Scope()
		default:
			return false
		}
	}
}

// fresh reports whether e makes what it gives; no expression at all is a
// variable's zero value.
func fresh(e ast.Expr) bool {
	if e == nil {
		return true
	}
	switch x := unparen(e).(type) {
	case *ast.CompositeLit:
		return true
	case *ast.UnaryExpr:
		_, ok := unparen(x.X).(*ast.CompositeLit)
		return x.Op == token.AND && ok
	case *ast.CallExpr:
		id, ok := unparen(x.Fun).(*ast.Ident)
		return ok && (id.Name == "new" || id.Name == "make")
	}
	return false
}

// checkFn lists f's writes with no barrier.
func (c *barrierChecker) checkFn(f *fn) []unbarred {
	c.in = f.name
	type write struct {
		pos    token.Pos
		field  *types.Var
		root   types.Object
		shared bool // it goes into what a new object has of others
	}
	var (
		aliases            = map[types.Object]*types.Var{}
		made               = map[types.Object]token.Pos{}    // where the function makes a payload; NoPos where it has it from elsewhere
		from               = map[types.Object]types.Object{} // what the variable an alias names a part of
		shares             = map[types.Object][]string{}     // of what a maker gave, what is not new
		given              = map[types.Object]token.Pos{}    // the first call it gives one to
		writes             []write
		barriers, collects []token.Pos
		what               = map[token.Pos]string{}
		asks               []asked
		returns            []token.Pos
		leaves             [][2]token.Pos // the statements that return, whose calls nothing follows
		listed             []token.Pos    // where a holder is listed until it is written
		noted              []token.Pos    // where the next minor collection is told of a root's
		inPlace            []*ast.CallExpr
	)
	own := func(visit func(ast.Node)) {
		ast.Inspect(f.body(), func(n ast.Node) bool {
			if _, ok := n.(*ast.FuncLit); ok {
				return false
			}
			visit(n)
			return true
		})
	}
	define := func(l, r ast.Expr) {
		id, ok := unparen(l).(*ast.Ident)
		if !ok {
			return
		}
		o := c.object(id)
		if o == nil || o.Parent() == c.pkg.Scope() {
			return
		}
		if fresh(r) || c.makes(r) {
			shares[o] = append(shares[o], c.sharing(r)...)
			if _, ok := made[o]; !ok {
				made[o] = id.Pos()
			}
			return
		}
		made[o] = token.NoPos
		switch t := o.Type().Underlying().(type) {
		case *types.Pointer:
			// A pointer to a struct has the struct's own fields to name.
			if _, ok := t.Elem().Underlying().(*types.Struct); ok {
				if u, ok := unparen(r).(*ast.UnaryExpr); !ok || u.Op != token.AND {
					return
				}
			}
		case *types.Slice, *types.Map:
		default:
			return
		}
		if v, root := c.field(r, aliases); v != nil && aliases[o] == nil {
			aliases[o] = v
			from[o] = root
			if c.shared(r, shares, false) {
				shares[o] = append(shares[o], "")
			} else if at := made[root]; at.IsValid() {
				made[o] = at
			}
		}
	}
	own(func(n ast.Node) {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for i, l := range x.Lhs {
				if len(x.Lhs) == len(x.Rhs) {
					define(l, x.Rhs[i])
				} else if o := c.object(l); o != nil {
					made[o] = token.NoPos
					if c.makes(x.Rhs[0]) {
						made[o] = l.Pos()
						shares[o] = append(shares[o], c.sharing(x.Rhs[0])...)
					}
				}
			}
		case *ast.ValueSpec:
			for i, n := range x.Names {
				if len(x.Values) == len(x.Names) {
					define(n, x.Values[i])
				} else if len(x.Values) == 0 {
					define(n, nil)
				}
			}
		}
	})
	own(func(n ast.Node) {
		switch x := n.(type) {
		case *ast.IfStmt:
			told := c.remembers(x)
			inPlace = append(inPlace, told...)
			for _, t := range terms(x.Cond) {
				if len(told) == 0 || !c.same(c.untold(t), told[0].Args[0], x.Body) {
					asks = append(asks, c.asks(t, x.Body, false)...)
				}
			}
			if x.Else != nil {
				asks = append(asks, c.asks(x.Cond, x.Else, true)...)
			}
		case *ast.CaseClause:
			if len(x.Body) != 0 {
				cond := "no other case holds"
				if len(x.List) != 0 {
					cond = types.ExprString(x.List[0])
				}
				asks = append(asks, asked{x.Body[0].Pos(), x.End(), cond})
			}
		case *ast.ReturnStmt:
			returns = append(returns, x.Pos())
			leaves = append(leaves, [2]token.Pos{x.Pos(), x.End()})
		case *ast.AssignStmt:
			for i, l := range x.Lhs {
				if s, ok := unparen(l).(*ast.SelectorExpr); ok && s.Sel.Name == c.current && typeName(c.info.Types[s.X].Type) == "Runtime" {
					writes = append(writes, write{l.Pos(), c.info.Uses[s.Sel].(*types.Var), nil, false})
					continue
				}
				key := c.newKey(l)
				if _, ok := unparen(l).(*ast.Ident); ok || key == nil && !c.holds(c.info.Types[l].Type) && !c.number(l) || c.local(l) {
					continue
				}
				v, root := c.field(l, aliases)
				_, whole := unparen(l).(*ast.StarExpr)
				if _, ok := unparen(l).(*ast.IndexExpr); (ok || whole) && v == nil {
					// The whole of a payload, or of one in a list.
					if st, ok := c.info.Types[l].Type.Underlying().(*types.Struct); ok {
						for j := 0; j < st.NumFields() && v == nil; j++ {
							if c.traced[st.Field(j)] != "" {
								v = st.Field(j)
							}
						}
					}
				}
				if v == nil || key == nil && len(x.Lhs) == len(x.Rhs) && c.none(x.Rhs[i], types.ExprString(l)) && (!c.number(l) || c.info.Types[x.Rhs[i]].Value != nil || c.info.Types[x.Rhs[i]].IsNil()) {
					continue
				}
				in := c.shared(l, shares, true) || len(x.Lhs) == len(x.Rhs) && c.grows(x.Rhs[i], shares)
				writes = append(writes, write{l.Pos(), v, root, in})
			}
		case *ast.CallExpr:
			if id, ok := unparen(x.Fun).(*ast.Ident); ok && id.Name == "copy" && c.info.Types[id].IsBuiltin() {
				if v, root := c.field(x.Args[0], aliases); v != nil && c.holds(c.info.Types[x.Args[0]].Type) {
					writes = append(writes, write{x.Pos(), v, root, c.shared(x.Args[0], shares, false)})
				}
			}
			if o, ok := c.object(x.Fun).(*types.Func); ok && c.byObj[o.Origin()] != nil && c.writers[c.byObj[o.Origin()].name] {
				// Its receiver, or its first argument, is what it writes into.
				var into ast.Expr
				if s, ok := unparen(x.Fun).(*ast.SelectorExpr); ok && o.Type().(*types.Signature).Recv() != nil &&
					typeName(o.Type().(*types.Signature).Recv().Type()) != "Runtime" {
					into = s.X
				} else if len(x.Args) > 0 {
					into = x.Args[0]
				}
				if into != nil {
					v, root := c.field(into, aliases)
					if _, ok := c.info.Types[into].Type.Underlying().(*types.Slice); ok && v == nil {
						break // no payload's
					}
					writes = append(writes, write{x.End(), v, root, c.shared(into, shares, false)})
				}
			}
			if !c.leftOut(x) && c.among(x, c.newRoots) {
				noted = append(noted, x.Pos())
			} else if !c.leftOut(x) && c.among(x, c.lists) {
				listed = append(listed, x.Pos())
			} else if c.isBarrier(x) || slices.Contains(inPlace, x) && !c.leftOut(x) {
				barriers = append(barriers, x.Pos())
			} else if s := c.byCall[x]; s != nil && s.collects() {
				collects = append(collects, x.End())
				what[x.End()] = types.ExprString(x.Fun)
			}
			for _, a := range x.Args {
				if u, ok := unparen(a).(*ast.UnaryExpr); ok {
					a = u.X
				}
				if o := c.object(a); o != nil && !given[o].IsValid() {
					given[o] = x.Pos()
				}
			}
		}
	})
	between := func(a, b token.Pos) string {
		for _, p := range collects {
			if min(a, b) < p && p < max(a, b) && !slices.ContainsFunc(leaves, func(l [2]token.Pos) bool {
				return l[0] < p && p <= l[1] && l[1] <= max(a, b)
			}) {
				return what[p]
			}
		}
		return ""
	}
	var l []unbarred
	for _, w := range writes {
		tells := barriers
		if w.root != nil && c.isRoot(w.root, from) {
			if !c.passes(w.field) {
				continue
			}
			tells = append(slices.Clip(barriers), noted...)
		}
		if at := made[w.root]; at.IsValid() && !w.shared {
			if g := given[w.root]; !g.IsValid() || g > w.pos || between(at, w.pos) == "" {
				continue
			}
		}
		why, cond, ok := "", "", false
		for _, b := range listed {
			if b > w.pos {
				continue
			}
			if cond = askedOf(asks, returns, w.pos, b); cond == "" {
				ok = true
				break
			}
		}
		for _, b := range tells {
			if ok {
				break
			}
			if why = between(w.pos, b); why != "" {
				continue
			}
			if cond = askedOf(asks, returns, w.pos, b); cond == "" {
				ok = true
				break
			}
		}
		if !ok {
			field := "by the call"
			switch {
			case w.field == nil:
			case w.field.Name() == c.current:
				field = "the current realm"
			default:
				field = c.traced[w.field] + ": " + w.field.Name()
			}
			l = append(l, unbarred{w.pos, f.name, field, why, cond})
		}
	}
	return l
}

// asked is a part of a function that runs only where cond holds.
type asked struct {
	from, to token.Pos
	cond     string
}

// asks is what the block body asks for of the condition e: each of its terms
// but those that say there is something to tell of (c.sure), or for what runs
// where e does not hold, e itself.
func (c *barrierChecker) asks(e ast.Expr, body ast.Node, not bool) []asked {
	if not {
		return []asked{{body.Pos(), body.End(), "!(" + types.ExprString(e) + ")"}}
	}
	if b, ok := unparen(e).(*ast.BinaryExpr); ok && b.Op == token.LAND {
		return append(c.asks(b.X, body, false), c.asks(b.Y, body, false)...)
	}
	if t := types.ExprString(unparen(e)); !c.sure(t) {
		return []asked{{body.Pos(), body.End(), t}}
	}
	return nil
}

// sure reports whether the term t says no more than that there is something to
// tell of: a value written is a reference, a record has its number once the
// collector knows of it, and is then looked at for being new, a payload has its
// owner once it is attached, and a runtime closed collects no more.
func (c *barrierChecker) sure(t string) bool {
	return strings.HasSuffix(t, "recordID != 0") || strings.HasSuffix(t, ".heap != nil") || strings.HasSuffix(t, "heapClosed") ||
		strings.HasSuffix(t, ".owner != 0") || strings.HasSuffix(t, ".owner != heap.RefNull") || strings.HasSuffix(t, ".IsHeapRef()") ||
		c.certain[t] || c.certain[c.in+": "+t] || strings.HasPrefix(t, "!") && c.certain["!"+t[strings.LastIndex(t, ".")+1:]]
}

// askedOf is what the barrier at b asks for that the write at w before it does
// not, or that a return between the two leaves it out, or "".
func askedOf(asks []asked, returns []token.Pos, w, b token.Pos) string {
	in := func(a asked, p token.Pos) bool { return a.from <= p && p < a.to }
	for _, a := range asks {
		if in(a, b) && !in(a, w) {
			return a.cond
		}
	}
	for _, r := range returns {
		if w < r && r < b {
			return "it has not returned before"
		}
	}
	return ""
}

// excused is what checkFn finds in f but the writes excepted, which it notes in used:
// each by itself, so that another in the same function, or to the same field, is
// found, and so that one excepted for how it is told is found where it no longer is.
// A function excepted whole, for the layout one store of it gave a cache, hid
// that it told of none.
func (c *barrierChecker) excused(f *fn, used map[string]bool) (l []unbarred) {
	n := map[string]int{}
	for _, u := range c.checkFn(f) {
		key := f.name + ", " + u.field
		if u.call != "" || u.cond != "" {
			key += ", told"
		}
		if n[key]++; n[key] > 1 {
			key = fmt.Sprintf("%s (%d)", key, n[key])
		}
		if c.except[key] == "" {
			l = append(l, u)
		} else {
			used[key] = true
		}
	}
	return l
}

// checkBarriers lists the writes of references into payloads and records of
// which no barrier is told, but those in the functions excepted, and which
// of these exceptions something needs.
func checkBarriers(p *pkgInfo, r barrierRules) (l []unbarred, used map[string]bool) {
	g, done := linked(p, r.rules)
	defer done()
	c := &barrierChecker{graph: g, barrierRules: r, traced: map[*types.Var]string{}, each: map[*types.Var]bool{}, numbers: map[*types.Var]bool{}, memo: map[types.Type]bool{}}
	c.findTraced()
	used = map[string]bool{}
	for _, f := range g.fns {
		if f.body() == nil || c.inCollection(f) || c.writers[f.name] {
			continue
		}
		l = append(l, c.excused(f, used)...)
	}
	sort.Slice(l, func(i, j int) bool { return l[i].pos < l[j].pos })
	return l, used
}

func (u unbarred) String(p *pkgInfo) string {
	s := p.at(u.pos) + ": " + u.fn + " writes a reference to what a tracer reads (" + u.field + ")"
	if u.call != "" {
		return s + ", and may collect in " + u.call + " before it tells the barrier"
	}
	if u.cond != "" {
		return s + ", and tells the barrier only where " + u.cond
	}
	return s + " and tells no barrier"
}

func vmBarrierRules() barrierRules {
	const (
		held    = "the state is held while it runs (settleAwaitState, holdPayload)"
		weak    = "a site's cache holds what it names weakly, but for the array a literal's share, whose store touches the template"
		binding = "the binding is a frame's, which every collection visits, and one an arrow took unbound is listed (listUnboundThis)"
		built   = "its caller has just made the function and given it to nobody"
		kept    = "it writes back what the payload has already, less what is gone"
	)
	return barrierRules{
		rules:   vmRules(),
		tracers: set("TracePayload", "TraceRecord"),
		barriers: set("ObjectBarrier", "TouchRecord", "keyTold", "groupsTold", "touchModule", "touchRealm", "popRealm", "StoreRef",
			"ObjSetExtern", "objSetData", "newObjWith", "newStateWith", "newShapedWith", "RegisterRecord",
			// These tell of an object's payload.
			"rememberHelper", "traceWritten", "watchForCollection", "holdRecord"),
		records: set("Realm", "shape", "Module", "closureCode", "jitTemplate", "regCode", "Atom", "Runtime"),
		// What the JIT keeps of a function (jitYoung, checkJITListed).
		apart: set("traceJIT"),
		// The runtime's fields, and what is held until it closes: the
		// WebAssembly namespace's state and a client's session.
		roots: set("Runtime", "installation", "api", "session", "templateSites"),
		// Of the current realm; one that is not has no root.
		passed:   set("Realm", "templateSites"),
		newRoots: set("newRoots.add"),
		parts:    set("Realm.traceTemplateObjects"),
		makers:   set("newGoFuncObject", "genAlloc", "genAllocShaped", "newRecordRoom", "newUniqueShape", "newUniqueShapeOn", "newMemberCtor"),
		// The array of keys and the index are the layout's that the object leaves,
		// where an open mark may have been.
		shares: map[string][]string{"newUniqueShapeOn": {"keys", "index"}, "newUniqueShape": {"index"}},
		writers: set("Runtime.addDisposableResource", "Runtime.addDisposeCallback", "generator.keep", "generator.saveWith",
			"Runtime.suspendGenUpvalues", "regCopyWindow", "forInAgain", "ordElems.toDict", "ordElems.maybeDense", "ordElems.copyFrom",
			"funcData.setHomeObject", "funcData.setCtorShape", "funcData.setSuperCtor", "funcData.setFieldInit", "funcExtra.setNewTarget",
			"legacyRegExpStatics.setSubject", "passSide", "setRoot", "keyProgramSites", "jitNoteSeen"),
		swept:  set("propCache"),
		inside: set("rareOf", "classPart"),
		// A traced reference just made is one every collection visits until one
		// has ended.
		blanks:  set("AllocTracedRef", "Undefined", "Null", "elemHole", "noShape", "Int", "Float", "Bool", "undefinedList"),
		current: "Realm",
		// Of the current realm every collection visits what it holds.
		certain: set("keepRegistry: re != r.Realm"),
		except: map[string]string{
			"Runtime.startForIn, iterObject.TracePayload: keys":                        "the state is no object's until its cursor is made, and its keys are pinned",
			"Runtime.startForIn, iterObject.TracePayload: keys (2)":                    "the state is no object's until its cursor is made, and its keys are pinned",
			"Runtime.startForIn, iterObject.TracePayload: atoms":                       "the state is no object's until its cursor is made, and its keys are pinned",
			"Runtime.readArrayLike, arrayIterData.TracePayload: o":                     "the view is its caller's own, attached to an object after",
			"disposeAsyncState.step, disposeAsyncState.TracePayload: completion":       held,
			"disposeAsyncState.onRejected, disposeAsyncState.TracePayload: completion": held,
			"Runtime.openAsyncSource, fromAsyncState.TracePayload: target":             held,
			"Runtime.openAsyncSource, fromAsyncState.TracePayload: a":                  held,
			"Runtime.openAsyncSource, fromAsyncState.TracePayload: iter":               held,
			"Runtime.openAsyncSource, fromAsyncState.TracePayload: next":               held,
			"Runtime.openAsyncSource, fromAsyncState.TracePayload: target (2)":         held,
			"Runtime.failFromAsync, fromAsyncState.TracePayload: pendingReason":        held,
			"funcData.classPart, funcData.TracePayload: cls":                           kept,
			"funcData.begin, funcData.TracePayload: closure":                           built,
			"funcData.begin, funcData.TracePayload: name":                              built,
			"funcData.begin, funcData.TracePayload: extra":                             built,
			"Runtime.finishClosure, by the call":                                       built,
			"Runtime.newOwnFunction, funcData.TracePayload: extra":                     built,
			"Runtime.newOwnFunction, funcData.TracePayload: rare":                      built,
			"Runtime.newOwnFunction, funcData.TracePayload: lexThisRef":                built,
			"Runtime.newOwnFunction, funcData.TracePayload: extra (2)":                 built,
			"Runtime.newOwnFunction, funcData.TracePayload: cls":                       built,
			"Runtime.newOwnFunction, generator.TracePayload: upvalues":                 built,
			"init$32, moduleRecord.TraceRecord: frames":                                "the trace is one being taken, no object's yet",
			"Runtime.makeMainRealm, the current realm":                                 "the runtime's first realm",
			"Runtime.jitRegMakeLazy, the current realm":                                "it makes frames, and writes nothing of the realms it goes through",
			"Runtime.jitRegMakeLazy, the current realm (2)":                            "it makes frames, and writes nothing of the realms it goes through",
			"Runtime.jitCmpFill, templateRecord.TraceRecord: p1":                       weak,
			"Runtime.polyReread, templateRecord.TraceRecord: p1":                       weak,
			"propCache.refill, by the call":                                            weak,
			"propCache.refill, templateRecord.TraceRecord: p1":                         weak,
			"propCache.refillKeyed, templateRecord.TraceRecord: p1":                    weak,
			"Runtime.fillSetterCache, templateRecord.TraceRecord: p1":                  weak,
			"Runtime.cacheGlobal, templateRecord.TraceRecord: p1":                      weak,
			"cacheSweep.prop, templateRecord.TraceRecord: p1":                          weak,
			"cacheSweep.prop, templateRecord.TraceRecord: p1 (2)":                      weak,
			"Runtime.jitRegSuperMade, generator.TracePayload: value":                   binding,
			"jitSuperBound, generator.TracePayload: value":                             binding,
			"Runtime.jitBindThisSlow, generator.TracePayload: value":                   binding,
			"Runtime.regRunFD, generator.TracePayload: value":                          binding,
			"Runtime.regThisBinding, generator.TracePayload: value":                    binding,
			"Runtime.superBind, generator.TracePayload: value":                         binding,
			"Runtime.allocOrdElemsBox, iterObject.TracePayload: owner":                 "the owner is the record's own box, just made",
			"Runtime.throw, moduleRecord.TraceRecord: Value":                           "the value an error keeps is the error itself",
			"Runtime.throw, moduleRecord.TraceRecord: Value (2)":                       "the value an error keeps is the error itself",
			"setMathFns, realmRecord.TraceRecord: powFn":                               "the realm is being built, and is the current one",
			"setMathFns, realmRecord.TraceRecord: atan2Fn":                             "the realm is being built, and is the current one",
			"setMathFns, realmRecord.TraceRecord: hypotFn":                             "the realm is being built, and is the current one",
			"Runtime.regThrow, moduleRecord.TraceRecord: Value":                        "the exception is its caller's, no object's payload",
		},
	}
}
