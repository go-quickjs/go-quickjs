package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// A fn is a function declared in the package or a function literal in it.
type fn struct {
	name   string
	pkg    *types.Package
	decl   *ast.FuncDecl
	lit    *ast.FuncLit
	outer  *fn
	sig    *types.Signature
	calls  []*callSite
	via    *callSite // the call by which it may collect
	to     *fn       // what that calls, if it is no sink of another package's
	why    string    // set where it may: the sink reached
	params []*types.Var
	vars   map[int]*types.Var
	held   map[int]bool     // the parameters its caller must keep alive over the call
	first  map[int]heldOver // why held says so
	fills  map[int]bool     // the parameters into whose memory it, or what it calls, puts a reference
}

// all are f's parameters by their numbers, a method's receiver -1.
func (f *fn) all() map[int]*types.Var {
	if f.vars == nil {
		f.vars = map[int]*types.Var{}
		for i, v := range f.params {
			f.vars[i] = v
		}
		if f.sig != nil && f.sig.Recv() != nil {
			f.vars[-1] = f.sig.Recv()
		}
	}
	return f.vars
}

func (f *fn) body() *ast.BlockStmt {
	if f.lit != nil {
		return f.lit.Body
	}
	return f.decl.Body
}

// A callSite is one call in a function's own body, not in a literal of its.
type callSite struct {
	in   *fn
	expr *ast.CallExpr
	to   []*fn
	sink string
	// quiet is set where collections are held off (Heap.EnterNoGC) while it
	// runs, and deferred where it runs as its function ends.
	quiet, deferred bool
}

func (c *callSite) collects() bool {
	if c.quiet {
		return false
	}
	if c.sink != "" {
		return true
	}
	for _, f := range c.to {
		if f.why != "" {
			return true
		}
	}
	return false
}

// A graph is the package's call graph: a call of a function value goes to
// what is assigned to the variable, field or parameter called, and where
// that is not known, to every function of the type whose value is taken.
type graph struct {
	*pkgInfo
	fns    []*fn
	byObj  map[types.Object]*fn
	byLit  map[*ast.FuncLit]*fn
	byCall map[*ast.CallExpr]*callSite
	taken  map[*fn]bool
	flows  map[types.Object][]ast.Expr // what is assigned to a function variable
	given  map[types.Object]bool       // the variables assigned one of a call's results
	sets   map[types.Object]*valueSet
	busy   map[*fn]bool
	bySig  map[string][]*fn
	// quietBy are the lines whose noscript note says something: they call a method of
	// an interface's.
	quietBy map[string]bool
	open    bool // every entry of the host's is taken for one that lets collections run
	loud    bool // where collections are held off makes no difference
}

type valueSet struct {
	fns  map[*fn]bool
	open bool // assigned something unknown, too
}

func recvName(d *ast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return ""
	}
	t := d.Recv.List[0].Type
	for {
		switch x := t.(type) {
		case *ast.StarExpr:
			t = x.X
		case *ast.IndexExpr:
			t = x.X
		case *ast.IndexListExpr:
			t = x.X
		case *ast.Ident:
			return x.Name + "."
		default:
			return ""
		}
	}
}

func isFunc(t types.Type) bool {
	if t == nil {
		return false
	}
	_, ok := t.Underlying().(*types.Signature)
	return ok
}

func unparen(e ast.Expr) ast.Expr { return ast.Unparen(e) }

// object is the variable, field or function e names, or nil.
func (g *graph) object(e ast.Expr) types.Object {
	switch x := unparen(e).(type) {
	case *ast.Ident:
		if o := g.info.Uses[x]; o != nil {
			return o
		}
		return g.info.Defs[x]
	case *ast.SelectorExpr:
		return g.info.Uses[x.Sel]
	case *ast.IndexExpr: // a generic function's instance
		if o, ok := g.object(x.X).(*types.Func); ok {
			return o
		}
	}
	return nil
}

func newGraph(p *pkgInfo) *graph {
	g := &graph{pkgInfo: p, byObj: map[types.Object]*fn{}, byLit: map[*ast.FuncLit]*fn{}, byCall: map[*ast.CallExpr]*callSite{},
		taken: map[*fn]bool{}, flows: map[types.Object][]ast.Expr{}, sets: map[types.Object]*valueSet{}, given: map[types.Object]bool{}, busy: map[*fn]bool{}, bySig: map[string][]*fn{}, quietBy: map[string]bool{}}
	for _, file := range p.files {
		pkg := p.pkgOf(file)
		for _, d := range file.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok {
				if gd, ok := d.(*ast.GenDecl); ok && gd.Tok == token.VAR {
					// A package variable's literal functions.
					g.addLits(&fn{name: "var", pkg: pkg}, gd)
				}
				continue
			}
			f := &fn{name: recvName(fd) + fd.Name.Name, decl: fd}
			if o := p.info.Defs[fd.Name]; o != nil {
				f.name, f.pkg = p.name(o, f.name), o.Pkg()
				f.sig = o.Type().(*types.Signature)
				g.byObj[o] = f
			}
			g.fns = append(g.fns, f)
			if fd.Body != nil {
				g.addLits(f, fd.Body)
			}
		}
	}
	for _, f := range g.fns {
		if f.sig != nil {
			for i := 0; i < f.sig.Params().Len(); i++ {
				f.params = append(f.params, f.sig.Params().At(i))
			}
		}
	}
	for _, file := range p.files {
		g.collectFlows(file)
	}
	return g
}

func (g *graph) addLits(outer *fn, n ast.Node) {
	k := 0
	var walk func(outer *fn, n ast.Node)
	walk = func(outer *fn, n ast.Node) {
		ast.Inspect(n, func(m ast.Node) bool {
			l, ok := m.(*ast.FuncLit)
			if !ok {
				return true
			}
			k++
			f := &fn{name: outer.name + "$" + strconv.Itoa(k), lit: l, outer: outer, pkg: outer.pkg}
			f.sig, _ = g.info.Types[l].Type.Underlying().(*types.Signature)
			g.fns = append(g.fns, f)
			g.byLit[l] = f
			walk(f, l.Body)
			return false
		})
	}
	walk(outer, n)
}

// collectFlows records what each function variable, field and parameter of
// the file's code is given, and which functions' values are taken.
func (g *graph) collectFlows(file *ast.File) {
	give := func(o types.Object, e ast.Expr) {
		if o != nil && e != nil && isFunc(o.Type()) {
			g.flows[o] = append(g.flows[o], e)
		}
	}
	called := map[ast.Expr]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			called[unparen(x.Fun)] = true
			sig, ok := g.info.Types[x.Fun].Type.(*types.Signature)
			if !ok {
				return true
			}
			var f *types.Func
			f, _ = g.object(x.Fun).(*types.Func)
			for i, a := range x.Args {
				if !isFunc(g.info.Types[a].Type) || sig.Params().Len() == 0 {
					continue
				}
				j := min(i, sig.Params().Len()-1)
				if f != nil {
					if t := g.byObj[f.Origin()]; t != nil && j < len(t.params) {
						give(t.params[j], a)
					}
				} else if l, ok := unparen(x.Fun).(*ast.FuncLit); ok {
					give(g.byLit[l].sig.Params().At(j), a)
				}
			}
		case *ast.AssignStmt:
			if len(x.Lhs) == len(x.Rhs) {
				for i := range x.Lhs {
					give(g.object(x.Lhs[i]), x.Rhs[i])
				}
			} else {
				for _, l := range x.Lhs {
					g.given[g.object(l)] = true
				}
			}
		case *ast.ValueSpec:
			if len(x.Names) == len(x.Values) {
				for i := range x.Names {
					give(g.info.Defs[x.Names[i]], x.Values[i])
				}
			} else if len(x.Values) > 0 {
				for _, n := range x.Names {
					g.given[g.info.Defs[n]] = true
				}
			}
		case *ast.CompositeLit:
			st, ok := g.info.Types[x].Type.Underlying().(*types.Struct)
			if !ok {
				return true
			}
			for i, e := range x.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					if id, ok := kv.Key.(*ast.Ident); ok {
						give(g.info.Uses[id], kv.Value)
					}
				} else if i < st.NumFields() {
					give(st.Field(i), e)
				}
			}
		case *ast.FuncLit:
			if !called[x] {
				g.taken[g.byLit[x]] = true
			}
		}
		return true
	})
	ast.Inspect(file, func(n ast.Node) bool {
		if e, ok := n.(ast.Expr); ok && !called[e] {
			switch x := e.(type) {
			case *ast.SelectorExpr:
				if f, ok := g.info.Uses[x.Sel].(*types.Func); ok {
					if t := g.byObj[f.Origin()]; t != nil {
						g.taken[t] = true
					}
				}
				ast.Inspect(x.X, func(ast.Node) bool { return true })
			case *ast.Ident:
				if f, ok := g.info.Uses[x].(*types.Func); ok && f.Type().(*types.Signature).Recv() == nil {
					if t := g.byObj[f.Origin()]; t != nil {
						g.taken[t] = true
					}
				}
			}
		}
		return true
	})
}

// values are the functions o may hold.
func (g *graph) values(o types.Object) *valueSet {
	if s := g.sets[o]; s != nil {
		return s
	}
	s := &valueSet{fns: map[*fn]bool{}}
	g.sets[o] = s
	if v, ok := o.(*types.Var); len(g.flows[o]) == 0 {
		// A field or variable of the package's own that nothing in it
		// assigns is a test's to set, and nil here.
		own := ok && !v.Exported() && g.pkgs[v.Pkg()] && (v.IsField() || g.global(v))
		s.open = !own
	}
	s.open = s.open || g.given[o]
	for _, e := range g.flows[o] {
		g.addValue(s, e)
	}
	return s
}

func (g *graph) addValue(s *valueSet, e ast.Expr) {
	switch x := unparen(e).(type) {
	case *ast.FuncLit:
		s.fns[g.byLit[x]] = true
		return
	case *ast.Ident:
		if x.Name == "nil" {
			return
		}
	}
	switch o := g.object(e).(type) {
	case *types.Func:
		if t := g.byObj[o.Origin()]; t != nil {
			s.fns[t] = true
		} else if g.pkgs[o.Pkg()] {
			s.open = true
		}
	case *types.Var:
		t := g.values(o)
		for f := range t.fns {
			s.fns[f] = true
		}
		s.open = s.open || t.open
	default:
		if x, ok := unparen(e).(*ast.CallExpr); ok && g.addResult(s, x) {
			return
		}
		s.open = true
	}
}

// addResult adds the functions the call's callee, one of the package's own,
// returns.
func (g *graph) addResult(s *valueSet, x *ast.CallExpr) bool {
	o, ok := g.object(x.Fun).(*types.Func)
	if !ok {
		return false
	}
	t := g.byObj[o.Origin()]
	if t == nil || t.body() == nil || t.sig.Results().Len() != 1 || g.busy[t] {
		return false
	}
	g.busy[t] = true
	defer delete(g.busy, t)
	ast.Inspect(t.body(), func(n ast.Node) bool {
		switch y := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			if len(y.Results) == 1 {
				g.addValue(s, y.Results[0])
			} else {
				s.open = true
			}
		}
		return true
	})
	return true
}

// calls reports whether f calls its parameter v itself.
func (g *graph) calls(f *fn, v *types.Var) bool {
	if f.body() == nil {
		return false
	}
	found := false
	ast.Inspect(f.body(), func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if x, ok := n.(*ast.CallExpr); ok && g.object(x.Fun) == types.Object(v) {
			found = true
		}
		return !found
	})
	return found
}

// like is ofType, kept.
func (g *graph) like(t types.Type) []*fn {
	sig, ok := t.Underlying().(*types.Signature)
	if !ok {
		return nil
	}
	k := types.TypeString(sig, nil)
	l, ok := g.bySig[k]
	if !ok {
		l = g.ofType(sig)
		g.bySig[k] = l
	}
	return l
}

// ofType are the functions of sig's type whose value is taken.
func (g *graph) ofType(sig *types.Signature) []*fn {
	var l []*fn
	plain := types.NewSignatureType(nil, nil, nil, sig.Params(), sig.Results(), sig.Variadic())
	for f := range g.taken {
		if f != nil && f.sig != nil && types.Identical(plain, types.NewSignatureType(nil, nil, nil, f.sig.Params(), f.sig.Results(), f.sig.Variadic())) {
			l = append(l, f)
		}
	}
	sort.Slice(l, func(i, j int) bool { return l[i].name < l[j].name })
	return l
}

// hostsCode is in the name of what a call reaches where it is code of the host's. Among
// what link cuts it says that such a call reaches no collection that is asked about.
const hostsCode = "the host's"

// link finds each call's callees and marks what may collect: whatever
// reaches one of the sinks by a call that cut does not name.
func (g *graph) link(sinks, cut map[string]bool) {
	callers := map[*fn][]*callSite{}
	methods := map[string][]*fn{}
	for _, f := range g.fns {
		if f.decl != nil && f.decl.Recv != nil {
			methods[f.decl.Name.Name] = append(methods[f.decl.Name.Name], f)
		}
	}
	for _, f := range g.fns {
		b := f.body()
		if b == nil {
			continue
		}
		quiet := g.stretches(b, func(name string, x *ast.CallExpr) bool {
			return isNoGC(name, x) && !(g.open && isEntry(name))
		}, "LeaveNoGC", "Exit", "ExitTo")
		deferred := map[*ast.CallExpr]bool{}
		ast.Inspect(b, func(n ast.Node) bool {
			if _, ok := n.(*ast.FuncLit); ok {
				return false
			}
			if d, ok := n.(*ast.DeferStmt); ok {
				deferred[d.Call] = true
			}
			x, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			c := &callSite{in: f, expr: x, quiet: !g.loud && quiet.has(x) && !deferred[x], deferred: deferred[x]}
			g.byCall[x] = c
			f.calls = append(f.calls, c)
			sig, ok := g.info.Types[x.Fun].Type.(*types.Signature)
			if !ok {
				return true // a conversion, a built-in
			}
			switch o := g.object(x.Fun).(type) {
			case *types.Func:
				t := g.byObj[o.Origin()]
				r := o.Type().(*types.Signature).Recv()
				switch {
				case t != nil:
					c.to = append(c.to, t)
					// What it calls of what it is given, it calls here.
					for i, a := range x.Args {
						if !isFunc(g.info.Types[a].Type) || len(t.params) == 0 {
							continue
						}
						if v := t.params[min(i, len(t.params)-1)]; g.calls(t, v) {
							s := &valueSet{fns: map[*fn]bool{}}
							g.addValue(s, a)
							for l := range s.fns {
								c.to = append(c.to, l)
							}
							if s.open {
								c.to = append(c.to, g.like(sig.Params().At(min(i, sig.Params().Len()-1)).Type())...)
							}
						}
					}
				case r != nil && types.IsInterface(r.Type()):
					if _, ok := g.noScript[g.at(x.Pos())]; ok {
						g.quietBy[g.at(x.Pos())] = true
						break
					}
					for _, m := range methods[o.Name()] {
						if types.Identical(r.Type(), errorType) && !g.outside(f) && g.outside(m) && !hostErrors[f.name] {
							continue
						}
						if types.Implements(m.sig.Recv().Type(), r.Type().Underlying().(*types.Interface)) {
							c.to = append(c.to, m)
						}
					}
					if g.outside(f) && len(c.to) == 0 && !reflects(r.Type()) {
						c.sink = "the host's " + typeName(r.Type()) + "." + o.Name()
					}
				default:
					// Another package's: what it is given to call it calls.
					n := o.Name()
					if r != nil {
						n = typeName(r.Type()) + "." + n
					}
					if o.Pkg() != nil {
						n = o.Pkg().Name() + "." + n
					}
					if sinks[n] {
						c.sink = n
					}
					if g.outside(f) && g.asksHost(n, x) {
						c.sink = n + " of the host's"
					}
					for _, a := range x.Args {
						if isFunc(g.info.Types[a].Type) {
							s := &valueSet{fns: map[*fn]bool{}}
							g.addValue(s, a)
							for t := range s.fns {
								c.to = append(c.to, t)
							}
						}
					}
				}
			case *types.Var:
				s := g.values(o)
				for t := range s.fns {
					c.to = append(c.to, t)
				}
				if s.open {
					c.to = append(c.to, g.like(sig)...)
					if g.outside(f) || hostCode[o.Name()] {
						c.sink = "the host's " + o.Name()
					}
				}
				if f.decl != nil && slices.Contains(f.params, o) {
					return true // the caller's call (above)
				}
			default:
				s := &valueSet{fns: map[*fn]bool{}}
				g.addValue(s, x.Fun)
				for t := range s.fns {
					c.to = append(c.to, t)
				}
				if s.open {
					c.to = append(c.to, g.like(sig)...)
				}
			}
			for _, t := range c.to {
				callers[t] = append(callers[t], c)
			}
			return true
		})
	}
	if !g.loud {
		g.setQuiet(callers)
	}
	var q []*fn
	mark := func(f *fn, why string, via *callSite, to *fn) {
		if f.why == "" && !cut[f.name] {
			f.why, f.via, f.to = why, via, to
			q = append(q, f)
		}
	}
	for _, f := range g.fns {
		if sinks[f.name] {
			mark(f, f.name, nil, nil)
		}
		for _, c := range f.calls {
			if cut[hostsCode] && strings.Contains(c.sink, hostsCode) {
				c.sink = ""
			}
			if c.sink != "" && !c.quiet {
				mark(f, c.sink, c, nil)
			}
		}
	}
	for len(q) > 0 {
		f := q[0]
		q = q[1:]
		for _, c := range callers[f] {
			if !c.quiet {
				mark(c.in, f.why, c, f)
			}
		}
	}
}

// setQuiet makes quiet each call in a function that is only ever called where
// collections are held off: by its name, in quiet calls or by functions that are
// so themselves. Another package may call an exported one, and what is taken as a
// value may be called anywhere.
func (g *graph) setQuiet(callers map[*fn][]*callSite) {
	quiet := map[*fn]bool{}
	for _, f := range g.fns {
		quiet[f] = f.decl != nil && !f.decl.Name.IsExported() && !g.taken[f] && len(callers[f]) != 0
	}
	for again := true; again; {
		again = false
		for f, ok := range quiet {
			if ok && slices.ContainsFunc(callers[f], func(c *callSite) bool { return !c.quiet && !quiet[c.in] }) {
				quiet[f], again = false, true
			}
		}
	}
	for f, ok := range quiet {
		if ok {
			for _, c := range f.calls {
				c.quiet = true
			}
		}
	}
}

func typeName(t types.Type) string {
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		t = p.Elem()
	}
	if n, ok := types.Unalias(t).(*types.Named); ok {
		return n.Obj().Name()
	}
	return ""
}

// path says by which calls f reaches a collection.
func path(f *fn) string {
	var l []string
	for ; f != nil; f = f.to {
		l = append(l, f.name)
		if f.via != nil && f.via.sink != "" {
			l = append(l, f.via.sink)
		}
	}
	return strings.Join(l, " > ")
}

// A stretch is a part of a function's text, and stretches are some.
type stretch struct{ from, to token.Pos }
type stretches []stretch

func (l stretches) has(n ast.Node) bool {
	for _, s := range l {
		if s.from <= n.Pos() && n.End() <= s.to {
			return true
		}
	}
	return false
}

// stretches are those of body from the end of each call that begins one to the
// next that ends one, or to the body's end where only a deferred call does.
func (g *graph) stretches(body *ast.BlockStmt, begins func(name string, x *ast.CallExpr) bool, ends ...string) (l stretches) {
	from := token.NoPos
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit, *ast.DeferStmt:
			return false
		case *ast.CallExpr:
			o := g.object(x.Fun)
			if o == nil {
				return true
			}
			if begins(o.Name(), x) {
				if from == token.NoPos {
					from = x.End()
				}
			} else if from != token.NoPos && slices.Contains(ends, o.Name()) {
				l, from = append(l, stretch{from, x.Pos()}), token.NoPos
			}
		}
		return true
	})
	if from != token.NoPos {
		l = append(l, stretch{from, body.End()})
	}
	return l
}

// isNoGC reports whether x, a call of the function name, holds collections off:
// so does the entry of a method that is not made to be collected in.
func isNoGC(name string, x *ast.CallExpr) bool {
	if name == "EnterNoGC" {
		return true
	}
	if isEntry(name) {
		id, ok := unparen(x.Args[0]).(*ast.Ident)
		return ok && id.Name == "false"
	}
	return false
}

// isEntry reports whether name is that of a function by which the host enters.
func isEntry(name string) bool {
	return name == "enterHost" || name == "EnterEntry" || name == "EnterGuard"
}

// outside reports whether f is of a package that uses p.
func (g *graph) outside(f *fn) bool { return f.pkg != g.pkg }

// asksHost reports whether x, a call of another package's function n, runs code
// of the host's: a function it gave, or the methods by which a value of its is
// printed.
func (g *graph) asksHost(n string, x *ast.CallExpr) bool {
	if n == "reflect.Value.Call" || n == "reflect.Value.CallSlice" {
		return true
	}
	if !strings.HasPrefix(n, "fmt.") {
		return false
	}
	for _, a := range x.Args {
		if t := g.info.Types[a].Type; t != nil && types.IsInterface(t) && !types.Identical(t, errorType) && !reflects(t) {
			return true
		}
	}
	return false
}

// reflects reports whether t is package reflect's own interface, whose methods are
// that package's.
func reflects(t types.Type) bool { return t.String() == "reflect.Type" }
