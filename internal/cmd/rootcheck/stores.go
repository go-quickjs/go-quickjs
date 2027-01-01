package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
	"sort"
	"strings"
)

// Stores: what is written into the slots of a storage by a slice of them (elems.go).
//
// A minor collection looks into an old storage only where it has been told of it, so a
// function that puts a reference into one by a slice tells of it too, with nothing between
// the two that may collect; so does one that moves what is there from slot to slot, since an
// old storage of many slots is told of by parts. A storage the function has just made is
// young, and needs no word until a collection may have come.
//
// A function may leave the telling to who gave it the slice. So each that writes into a
// parameter is known by that, whatever it calls in turn, and the call is a write of its
// caller's. Where it may collect after it has written, no word of the caller's comes in
// time: a list of Go's is what such a function is for.
//
// checkStores knows which slices lead into storage from checkStorage, by variables,
// parameters, results and fields. It does not compare what is told with what is written:
// a word of one storage is taken for the next.

// A storeRules is what checkStores asks of a package beyond the storage's rules.
type storeRules struct {
	barriers barrierRules
	// tells are the functions that tell of a storage, or of an object whose slots lie in it.
	tells map[string]bool
	// writers are the functions of other packages that write into the slice they are given
	// first, and readers those that write into none.
	writers, readers map[string]bool
	// blanks are the functions and variables more whose values have no reference, and
	// unboxed the methods that give the same value as another type.
	blanks, unboxed map[string]bool
	// heapRef is the method that says of a value whether it is a reference, and imm the one
	// that says it is none.
	heapRef, imm string
	// sure are parts of the conditions that say no more than that there is something to tell.
	sure []string
}

func vmStoreRules() storeRules {
	return storeRules{
		barriers: vmBarrierRules(),
		tells:    set("StoreElemRange", "ElementBarrier", "ElementBarrierRef", "RememberOwner", "ObjectBarrier"),
		writers: set("slices.Sort", "slices.SortFunc", "slices.SortStableFunc", "slices.Reverse", "slices.Insert", "slices.Delete",
			"slices.DeleteFunc", "slices.Replace", "slices.Compact", "slices.CompactFunc", "sort.Slice", "sort.SliceStable"),
		readers: set("slices.ContainsFunc", "slices.Clone", "heap.Heap.ObjAppendElems"),
		blanks:  set("deletedKey", "regNum"), unboxed: set("HeapValue"), heapRef: "IsHeapRef", imm: "isImm",
		sure: []string{"FlagLogged == 0", "IsCarded()", "ColorMask != heap.ColorYoung", ".IsHeapRef()", ".isImm()"},
	}
}

// A storeFinding is a write into a storage of which the collector is not told.
type storeFinding struct {
	in   *fn
	pos  token.Pos
	name string // the slice
	what string
}

func (f storeFinding) String(p *pkgInfo) string {
	return fmt.Sprintf("%s: %s: %s %s", p.at(f.pos), f.in.name, f.name, f.what)
}

// A store is a write by a slice: where, the slice, what it leads into, and, of a call's, what
// the callee does.
type store struct {
	at  ast.Node
	by  ast.Expr
	l   uint64
	via *fn
	// from are the fields that the slice may have been read from.
	from []*types.Var
	writing
}

// writing is what a function does with what a parameter leads into: whether it writes
// there, and may collect after it has, or at all. of are the parameters whose values it
// writes, by 1<<(i+1), and others is set where it writes something else.
type writing struct {
	writes, after, any, others bool
	of                         uint64
}

type storeChecker struct {
	*storageChecker
	r    storeRules
	refs *barrierChecker
	// may is the graph in which it is known what collects.
	may  *graph
	sums map[*fn]map[int]writing
	// fields is what is done with the slice that a field is given: so much its giver does.
	fields map[*types.Var]writing
	// unknown are the functions of other packages that are given a slice of storage, of
	// which the rules say nothing.
	unknown map[string]bool
	stores  map[string]storeFinding
	needed  map[string]bool
	last    bool
	seen    int // the writes into storage
}

// checkStores lists the writes into storage of which the collector is not told, in the
// packages asked about. A line's note (// store: reason) says why one is in order; noted are
// the lines of those that are needed.
func checkStores(p *pkgInfo, sc *storageChecker, r storeRules) (found []storeFinding, noted map[string]bool, c *storeChecker) {
	g, done := linked(p, r.barriers.rules)
	defer done()
	c = &storeChecker{storageChecker: sc, r: r, may: g, sums: map[*fn]map[int]writing{}, fields: map[*types.Var]writing{}, unknown: map[string]bool{},
		stores: map[string]storeFinding{}, needed: map[string]bool{},
		refs: &barrierChecker{graph: g, barrierRules: r.barriers, memo: map[types.Type]bool{}}}
	c.refs.blanks = maps.Clone(r.barriers.blanks)
	maps.Copy(c.refs.blanks, r.blanks)
	c.each(c.writesOf)
	c.last = true
	for _, f := range c.fns {
		if f.body() != nil {
			c.writesOf(f)
		}
	}
	for _, f := range c.stores {
		if c.storageChecker.asked(f.in) {
			found = append(found, f)
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].pos < found[j].pos })
	return found, c.needed, c
}

// collecting reports whether the call may collect.
func (c *storeChecker) collecting(x *ast.CallExpr) bool {
	s := c.may.byCall[x]
	return s != nil && s.collects()
}

// writesOf finds f's writes into storage, and what it writes into what it is given.
func (c *storeChecker) writesOf(f *fn) {
	l := c.storesOf(f)
	if len(l) == 0 {
		return
	}
	var tells, collects []*ast.CallExpr
	var asks []asked
	var returns []*ast.ReturnStmt
	own(f, func(n ast.Node) {
		switch x := n.(type) {
		case *ast.CallExpr:
			if o, ok := c.object(x.Fun).(*types.Func); ok && c.r.tells[o.Name()] {
				tells = append(tells, x)
			} else if c.collecting(x) {
				collects = append(collects, x)
			}
		case *ast.IfStmt:
			for _, t := range terms(x.Cond) {
				if s := types.ExprString(t); !c.isSure(s) {
					asks = append(asks, asked{x.Body.Pos(), x.Body.End(), s})
				}
			}
			if s := types.ExprString(x.Cond); x.Else != nil && !c.isSure(s) {
				asks = append(asks, asked{x.Else.Pos(), x.Else.End(), "!(" + s + ")"})
			}
		case *ast.CaseClause:
			if len(x.Body) != 0 {
				s := "no other case holds"
				if len(x.List) != 0 {
					s = types.ExprString(x.List[0])
				}
				asks = append(asks, asked{x.Body[0].Pos(), x.End(), s})
			}
		case *ast.ReturnStmt:
			returns = append(returns, x)
		}
	})
	// between is a call that may collect after a and before b, in the text or by a loop that
	// has one of the two in it.
	between := func(a, b ast.Node) *ast.CallExpr {
		for _, x := range collects {
			if within(x, a) || within(x, b) {
				continue
			}
			if x.Pos() > min(a.Pos(), b.Pos()) && x.Pos() < max(a.Pos(), b.Pos()) && c.reaches(x, b, token.NoPos) {
				return x
			}
			for o := c.loop(x); o != nil; o = c.loop(o) {
				if within(a, o) != within(b, o) && !c.leaves(x, o) {
					return x
				}
			}
		}
		return nil
	}
	for _, w := range l {
		if c.last && w.l&anyStorage != 0 {
			c.seen++
		}
		why := ""
		if w.after {
			why = "may collect after it has written"
		} else {
			told := false
			for _, t := range tells {
				if x := between(w.at, t); x != nil {
					why = "may be collected in " + types.ExprString(x.Fun) + " before the collector is told"
					continue
				}
				cond := ""
				for _, a := range asks {
					if within(t, span{a.from, a.to}) && !within(w.at, span{a.from, a.to}) {
						cond = a.cond
					}
				}
				for _, r := range returns {
					if w.at.End() <= r.Pos() && r.Pos() < t.Pos() && c.reaches(w.at, r, token.NoPos) {
						cond = "it has not returned before"
					}
				}
				if cond != "" {
					why = "the collector is told only where " + cond
					continue
				}
				told = true
				break
			}
			if told {
				continue
			}
			if why == "" {
				why = "and nobody tells the collector"
			}
		}
		// What f has made, and no collection has seen.
		if at, ok := c.freshSlice(f, w.by, 0); ok && !w.after && !w.any && (at == nil || between(at, w.at) == nil) {
			continue
		}
		after := w.after
		for _, x := range collects {
			after = after || !within(x, w.at) && c.reaches(w.at, x, token.NoPos)
		}
		c.leave(f, w.l, writing{true, after, w.any || len(collects) != 0, w.others, w.of})
		for _, v := range w.from {
			// What of is counted by is f's parameters, which the field's giver has not.
			join(c, c.fields, v, writing{true, after, w.any || len(collects) != 0, true, 0})
		}
		if w.l&anyStorage == 0 || !c.last {
			continue
		}
		at := c.at(w.at.Pos())
		if _, ok := c.inStores[at]; ok {
			c.needed[at] = true
			continue
		}
		what := "is written to, " + why
		if w.via != nil {
			what = "is written to by " + w.via.name + ", " + why
			if w.after {
				what = "is written to by " + w.via.name + ", which " + why
			}
		}
		c.stores[fmt.Sprint(at, f.name, types.ExprString(w.by))] = storeFinding{in: f, pos: w.at.Pos(), name: types.ExprString(w.by), what: what}
	}
}

// span is a stretch of the text.
type span [2]token.Pos

func (s span) Pos() token.Pos { return s[0] }
func (s span) End() token.Pos { return s[1] }

func (c *storeChecker) isSure(cond string) bool {
	return slices.ContainsFunc(c.r.sure, func(s string) bool { return strings.Contains(cond, s) })
}

// leave notes what f, or a function it is in, does with the parameters that l leads into.
func (c *storeChecker) leave(f *fn, l uint64, w writing) {
	for g := f; g != nil; g = g.outer {
		for i, v := range g.all() {
			if i >= most || l&(ofParam<<(i+1)) == 0 || !c.slots(v.Type()) {
				continue
			}
			if c.sums[g] == nil {
				c.sums[g] = map[int]writing{}
			}
			w := w
			w.others = w.others || g != f
			join(c, c.sums[g], i, w)
		}
	}
}

// join adds w to what m has of k.
func join[K comparable](c *storeChecker, m map[K]writing, k K, w writing) {
	now := m[k]
	now = writing{true, now.after || w.after, now.any || w.any, now.others || w.others, now.of | w.of}
	if now != m[k] {
		m[k], c.grew = now, true
	}
}

// fieldsOf are the fields that the slice e, used by at in f, may have been read from.
func (c *storeChecker) fieldsOf(f *fn, e ast.Expr, at ast.Node, deep int) (l []*types.Var) {
	if deep > 8 {
		return nil
	}
	switch x := unparen(e).(type) {
	case *ast.SliceExpr:
		return c.fieldsOf(f, x.X, at, deep+1)
	case *ast.SelectorExpr:
		if v, ok := c.object(x).(*types.Var); ok && v.IsField() && c.slots(v.Type()) {
			return []*types.Var{v}
		}
	case *ast.Ident:
		v, _ := c.object(x).(*types.Var)
		y := c.vars[f][v]
		if v == nil || y == nil {
			return nil
		}
		// What it was given before the last of its block, or of one around it, is gone.
		last := token.NoPos
		for _, d := range y.defs {
			if _, ok := c.parents[d].(*ast.BlockStmt); ok && d.End() <= at.Pos() && within(at, c.parents[d]) {
				last = max(last, d.Pos())
			}
		}
		for _, d := range y.defs {
			if d.Pos() < last {
				continue
			}
			c.values(d, func(to, from ast.Expr, _ int) {
				if c.object(to) == types.Object(v) {
					l = append(l, c.fieldsOf(f, from, d, deep+1)...)
				}
			})
		}
	}
	return l
}

// storesOf are f's writes by slices that lead into storage, or into what it is given.
func (c *storeChecker) storesOf(f *fn) (l []store) {
	add := func(at ast.Node, by ast.Expr, via *fn, w writing) {
		if k, from := c.into(by, 0), c.fieldsOf(f, by, at, 0); k != 0 || len(from) != 0 {
			l = append(l, store{at, by, k, via, from, w})
		}
	}
	// give is a slice put into a field: it is written to as the field's is.
	give := func(at ast.Node, field, e ast.Expr) {
		v, ok := c.object(field).(*types.Var)
		if !ok || !v.IsField() || !c.fields[v].writes {
			return
		}
		// Of storage itself the field is known to lead there, and its writers are looked at.
		if k := c.into(e, 0) &^ anyStorage; k != 0 {
			l = append(l, store{at, e, k, nil, nil, c.fields[v]})
		}
	}
	others := writing{writes: true, others: true}
	own(f, func(n ast.Node) {
		switch x := n.(type) {
		case *ast.KeyValueExpr:
			if _, ok := x.Key.(*ast.Ident); ok {
				give(x, x.Key, x.Value)
			}
		case *ast.AssignStmt:
			for i, to := range x.Lhs {
				if s, ok := unparen(to).(*ast.SelectorExpr); ok && len(x.Lhs) == len(x.Rhs) {
					give(x, s, x.Rhs[i])
				}
				if !c.refs.holds(c.typeOf(to)) {
					continue
				}
				by, k := c.written(to)
				if k == 0 {
					by, k = c.atAddress(f, to)
				}
				var from []*types.Var
				if y, ok := unparen(to).(*ast.IndexExpr); ok {
					if from = c.fieldsOf(f, y.X, x, 0); k == 0 {
						by = y.X
					}
				}
				if k == 0 && len(from) == 0 {
					continue
				}
				w := others
				if len(x.Lhs) == len(x.Rhs) {
					if c.none(f, x.Rhs[i], to, x) {
						continue
					}
					w = c.valueOf(f, x.Rhs[i])
				}
				l = append(l, store{x, by, k, nil, from, w})
			}
		case *ast.CallExpr:
			if o, ok := c.object(x.Fun).(*types.Builtin); ok {
				switch o.Name() {
				case "copy":
					if c.refs.holds(c.typeOf(x.Args[0])) {
						add(x, x.Args[0], nil, others)
					}
				case "append":
					// Past the slice's end: nothing of the slice that a field was given.
					if k := c.into(x.Args[0], 0); k != 0 && len(x.Args) > 1 && c.refs.holds(c.typeOf(x.Args[0])) {
						l = append(l, store{x, x.Args[0], k, nil, nil, others})
					}
				}
				return
			}
			s := c.byCall[x]
			o, name := c.function(x)
			if o != nil && !c.pkgs[o.Pkg()] {
				for i := -1; i < len(x.Args); i++ {
					a := c.operand(x, i)
					if a == nil || c.into(a, 0) == 0 || !c.refs.holds(c.typeOf(a)) {
						continue
					}
					switch {
					case c.r.writers[name] && i == 0:
						may := c.collecting(x)
						add(x, a, nil, writing{true, may, may, true, 0})
					case !c.r.readers[name] && c.r0(name) == 0:
						c.unknown[name] = true
					}
				}
				return
			}
			if s == nil {
				return
			}
			for _, t := range s.to {
				for i := -1; i < len(x.Args); i++ {
					a := c.operand(x, i)
					j := i
					if t.sig != nil && t.sig.Variadic() {
						j = min(j, t.sig.Params().Len()-1)
					}
					w := c.sums[t][j]
					if a == nil || !w.writes || c.into(a, 0) == 0 && len(c.fieldsOf(f, a, x, 0)) == 0 {
						continue
					}
					// Of the values that it is given to write, those that may be references.
					of := w.of
					w.of = 0
					for k := range t.all() {
						if b := c.operand(x, k); k < most && of&(1<<(k+1)) != 0 && (b == nil || !c.none(f, b, nil, x)) {
							v := writing{others: true}
							if b != nil {
								v = c.valueOf(f, b)
							}
							w.others, w.of = w.others || v.others, w.of|v.of
						}
					}
					if w.others || w.of != 0 {
						add(x, a, t, w)
					}
				}
			}
		}
	})
	return l
}

// atAddress is the pointer by which an assignment to e writes where that is made of an
// address in a variable, and what it leads into: storage of any kind where nothing says what
// lies there.
func (c *storeChecker) atAddress(f *fn, e ast.Expr) (ast.Expr, uint64) {
	s, ok := unparen(e).(*ast.StarExpr)
	if !ok {
		return nil, 0
	}
	x, ok := unparen(s.X).(*ast.CallExpr)
	if !ok || !c.info.Types[x.Fun].IsType() {
		return nil, 0
	}
	var at func(e ast.Expr, deep int) uint64
	at = func(e ast.Expr, deep int) (l uint64) {
		l = c.address(e)
		ast.Inspect(e, func(n ast.Node) bool {
			if u, ok := n.(*ast.UnaryExpr); ok && u.Op == token.AND {
				return false // a field's or a variable's own
			}
			id, ok := n.(*ast.Ident)
			if !ok || deep > 8 {
				return true
			}
			v, _ := c.object(id).(*types.Var)
			if v == nil || v.Type().Underlying() != types.Typ[types.UnsafePointer] {
				return true
			}
			d := c.vars[f][v]
			if d == nil || len(d.defs) == 0 || v.IsField() {
				l |= anyStorage
				return true
			}
			for _, d := range d.defs {
				c.values(d, func(to, from ast.Expr, _ int) {
					if c.object(to) == types.Object(v) {
						l |= at(from, deep+1)
					}
				})
			}
			return true
		})
		return l
	}
	return x, at(x.Args[0], 0)
}

// none reports whether the value e, written to what to names, if anything, by at, is no
// reference: by what it is, or by what the code has asked of it to come there.
func (c *storeChecker) none(f *fn, e, to ast.Expr, at ast.Node) bool {
	for {
		x, ok := unparen(e).(*ast.CallExpr)
		if !ok {
			break
		}
		s, ok := unparen(x.Fun).(*ast.SelectorExpr)
		if !ok || !c.r.unboxed[s.Sel.Name] {
			break
		}
		e = s.X
	}
	name := ""
	if to != nil {
		name = types.ExprString(to)
	}
	if c.refs.none(e, name) || c.blank(f, e, 0) {
		return true
	}
	v, _ := c.object(e).(*types.Var)
	if v == nil || c.vars[f][v] == nil {
		return false
	}
	asks := func(cond ast.Expr, method string) bool {
		return slices.ContainsFunc(terms(cond), func(t ast.Expr) bool {
			x, ok := unparen(t).(*ast.CallExpr)
			if !ok {
				return false
			}
			s, ok := unparen(x.Fun).(*ast.SelectorExpr)
			return ok && s.Sel.Name == method && c.object(s.X) == types.Object(v)
		})
	}
	for n := at; n != nil && n != ast.Node(f.body()); n = c.parents[n] {
		s, ok := c.parents[n].(*ast.IfStmt)
		if !ok || v.Pos() > s.Body.Pos() {
			continue
		}
		set := false
		for _, d := range c.vars[f][v].defs {
			set = set || within(d, s) && (s.Init == nil || !within(d, s.Init))
		}
		if !set && (n == ast.Node(s.Body) && asks(s.Cond, c.r.imm) || n == s.Else && len(terms(s.Cond)) == 1 && asks(s.Cond, c.r.heapRef)) {
			return true
		}
	}
	return false
}

// blank reports whether the value e is no reference, whichever of those that f gives the
// variables in it they have.
func (c *storeChecker) blank(f *fn, e ast.Expr, deep int) bool {
	if deep > 8 {
		return false
	}
	switch x := unparen(e).(type) {
	case *ast.CompositeLit:
		for _, el := range x.Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok {
				el = kv.Value
			}
			if !c.blank(f, el, deep+1) {
				return false
			}
		}
		return true
	case *ast.Ident:
		v, _ := c.object(x).(*types.Var)
		d := c.vars[f][v]
		if v == nil || d == nil || len(d.defs) == 0 || c.outer(f, v) || isParam(f, v) {
			break
		}
		for _, d := range d.defs {
			some, all := false, true
			c.values(d, func(to, from ast.Expr, _ int) {
				if c.object(to) == types.Object(v) {
					some, all = true, all && c.blank(f, from, deep+1)
				}
			})
			if !some || !all {
				return false
			}
		}
		return true
	}
	return c.refs.none(e, "")
}

// valueOf is the writing of the value e: a parameter of f's, or something else.
func (c *storeChecker) valueOf(f *fn, e ast.Expr) writing {
	if v, ok := c.object(e).(*types.Var); ok {
		for i, p := range f.all() {
			if p == v && i < most && c.vars[f][v] != nil && len(c.vars[f][v].defs) == 0 {
				return writing{writes: true, of: 1 << (i + 1)}
			}
		}
	}
	return writing{writes: true, others: true}
}

// r0 is whether the storage's rules name the function.
func (c *storeChecker) r0(name string) uint64 {
	s := c.storageChecker.r
	if s.same[name] || s.names[name] {
		return anyStorage
	}
	return s.sources[name] | s.addresses[name] | s.replaces[name]
}

// freshSlice reports whether the slice e is of a storage that f has made, or of an object
// that it has, and by which call, the last if by several, nil where it is Go's own memory.
func (c *storeChecker) freshSlice(f *fn, e ast.Expr, deep int) (at ast.Node, ok bool) {
	if deep > 20 {
		return nil, false
	}
	e = unparen(e)
	if t := c.info.Types[e]; t.Value != nil || t.IsNil() {
		return nil, true
	}
	if fresh(e) {
		return nil, true
	}
	switch x := e.(type) {
	case *ast.Ident:
		v, _ := c.object(x).(*types.Var)
		y := c.vars[f][v]
		if v == nil || y == nil || c.outer(f, v) || isParam(f, v) {
			return nil, false
		}
		ok = true
		for _, d := range y.defs {
			some := false
			c.values(d, func(to, from ast.Expr, i int) {
				if c.object(to) != types.Object(v) {
					return
				}
				some = true
				if a, made := c.freshSlice(f, from, deep+1); !made {
					ok = false
				} else if a != nil && (at == nil || a.Pos() > at.Pos()) {
					at = a
				}
			})
			ok = ok && some
		}
		return at, ok
	case *ast.SliceExpr:
		return c.freshSlice(f, x.X, deep+1)
	case *ast.IndexExpr:
		return c.freshSlice(f, x.X, deep+1)
	case *ast.StarExpr:
		return c.freshSlice(f, x.X, deep+1)
	case *ast.UnaryExpr:
		return c.freshSlice(f, x.X, deep+1)
	case *ast.SelectorExpr:
		return c.freshSlice(f, x.X, deep+1)
	case *ast.CallExpr:
		if c.info.Types[x.Fun].IsType() {
			return c.freshSlice(f, x.Args[0], deep+1)
		}
		if o, builtin := c.object(x.Fun).(*types.Builtin); builtin {
			if len(x.Args) != 0 && (o.Name() == "Slice" || o.Name() == "SliceData" || o.Name() == "Add" || o.Name() == "append") {
				return c.freshSlice(f, x.Args[0], deep+1)
			}
			return nil, false
		}
		if c.madeBy(x, 0) {
			return x, !c.collecting(x)
		}
		// One that gives a part of what it is given: its receiver's, or, of a method of the
		// runtime or the heap, its first operand's.
		o, _ := c.function(x)
		if o == nil {
			return nil, false
		}
		of := c.receiver(x)
		if of != nil {
			if n := typeName(c.typeOf(of)); n == "Runtime" || n == "Heap" || n == "Refs" {
				of = nil
			}
		}
		if of == nil && len(x.Args) != 0 {
			of = x.Args[0]
		}
		if of == nil {
			return nil, false
		}
		return c.freshSlice(f, of, deep+1)
	}
	return nil, false
}
