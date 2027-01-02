package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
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
	nodes  []ast.Node       // what is in its body, in the text's order, but in no literal (own)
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
	// own is set where the sink is what another package asks of the operands themselves:
	// an error's text, say. Nobody of the host's is given them.
	own bool
}

// mayCollect reports whether a call f makes may collect, one that is said to be its
// caller's among them: of a function that it was given.
func (f *fn) mayCollect() bool { return slices.ContainsFunc(f.calls, (*callSite).collects) }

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
	fns      []*fn
	byObj    map[types.Object]*fn
	byLit    map[*ast.FuncLit]*fn
	byCall   map[*ast.CallExpr]*callSite
	taken    map[*fn]bool
	flows    map[types.Object][]ast.Expr // what is assigned to a function variable
	given    map[types.Object]bool       // the variables assigned one of a call's results
	comes    map[types.Object]*valueSet  // what comes to each by itself, and from which others
	sets     map[types.Object]*valueSet  // and with what those have
	bySig    map[string][]*fn
	takings  []taking                       // the functions made values, each with its type there
	named    map[*types.TypeName][]ast.Expr // what is made a value of a named function type
	loose    map[*types.TypeName]bool       // the named function types that values come to unseen
	turns    map[types.Object][]*fn         // the functions that range over an iterator, by its parameter
	declared []*types.Named                 // the types whose methods an interface may have
	having   map[*types.Func]*methodSet     // those that do, by the interface's
	paramOf  map[types.Object]*fn           // the function of which each is a parameter
	anyNamed bool                           // a function comes to a type that is not known
	lost     []lostCall                     // the calls of which it is not known what they call
	asked    map[string][]*types.Interface  // by a method's name the interfaces of the module's packages that are not read
	kept     map[*types.Package][]*fn       // the functions that other packages have in fields of theirs
	hooks    map[types.Object]int           // the functions called that only a test or another build sets, which are nil here, and by how many
	used     map[string]bool                // what of placed was needed
	quietly  []quietCall                    // and the calls it was needed for
	// quietBy are the lines whose noscript note says something: they call a method of
	// an interface's, or print a value of the host's (asksHost).
	quietBy map[string]bool
	// givenAway are the types whose values another package alone has (isGivenAway).
	givenAway map[*types.TypeName]bool
	loud      bool // where collections are held off makes no difference
	open      bool // every entry of the host's is taken for one that lets collections run
	// within, where it is set, says instead which parts of a function's text the calls
	// asked about do not count in.
	within func(b *ast.BlockStmt) stretches
	// mayHold, where it is set, says which calls of the host's code count though that is
	// cut, and reasoned for which there is a reason that they do not come to a function.
	mayHold  func(c *callSite) bool
	reasoned func(c *callSite, to *fn) bool
}

// A valueSet is what a variable, field, parameter or operand may be.
type valueSet struct {
	fns   map[*fn]bool
	open  bool           // something unknown, too
	other bool           // and a function of another package, which calls none of these
	host  bool           // and one of the host's: it can be given or set from outside of the module
	far   bool           // and one of a package of the module's that is not read, which calls with it
	from  []types.Object // and what these have
	never []types.Object // the variables among them to which nothing comes: they are nil
}

func newValueSet() *valueSet { return &valueSet{fns: map[*fn]bool{}} }

// empty reports whether it is nothing at all: nil, for all that is seen.
func (s *valueSet) empty() bool { return len(s.fns) == 0 && !s.open && !s.other && !s.host }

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
			return origin(o)
		}
		return g.info.Defs[x]
	case *ast.SelectorExpr:
		return origin(g.info.Uses[x.Sel])
	case *ast.IndexExpr: // a generic function's instance
		if o, ok := g.object(x.X).(*types.Func); ok {
			return o
		}
	case *ast.IndexListExpr:
		if o, ok := g.object(x.X).(*types.Func); ok {
			return o
		}
	}
	return nil
}

// origin is the field as the generic type declares it, of which o is an instance's.
func origin(o types.Object) types.Object {
	if v, ok := o.(*types.Var); ok {
		return v.Origin()
	}
	return o
}

func newGraph(p *pkgInfo) *graph {
	g := &graph{pkgInfo: p, byObj: map[types.Object]*fn{}, byLit: map[*ast.FuncLit]*fn{}, byCall: map[*ast.CallExpr]*callSite{},
		taken: map[*fn]bool{}, flows: map[types.Object][]ast.Expr{}, sets: map[types.Object]*valueSet{}, comes: map[types.Object]*valueSet{}, given: map[types.Object]bool{}, bySig: map[string][]*fn{}, named: map[*types.TypeName][]ast.Expr{},
		hooks: map[types.Object]int{}, having: map[*types.Func]*methodSet{}, used: map[string]bool{}, paramOf: map[types.Object]*fn{}, loose: map[*types.TypeName]bool{}, turns: map[types.Object][]*fn{}, quietBy: map[string]bool{}}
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
				g.paramOf[f.sig.Params().At(i)] = f
			}
		}
	}
	for id, o := range p.info.Defs {
		if n, ok := o.(*types.TypeName); ok && id != nil && !n.IsAlias() {
			if t, ok := n.Type().(*types.Named); ok && !types.IsInterface(t) {
				g.declared = append(g.declared, t)
			}
		}
	}
	for _, in := range p.info.Instances {
		for a := range in.TypeArgs.Types() {
			if n := namedFunc(a); n != nil {
				g.loose[n] = true // what is made one inside of the generic code is not seen
			}
		}
	}
	for _, file := range p.files {
		g.collectFlows(file)
	}
	for _, file := range p.files {
		g.collectTurns(file)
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

// hostsCode is in the name of what a call reaches where it is code of the host's. Among
// what link cuts it says that such a call reaches no collection that is asked about.
const hostsCode = "the host's"

// link finds each call's callees and marks what may collect: whatever
// reaches one of the sinks by a call that cut does not name.
func (g *graph) link(sinks, cut map[string]bool) {
	callers := map[*fn][]*callSite{}
	for _, f := range g.fns {
		b := f.body()
		if b == nil {
			continue
		}
		quiet := g.stretches(b, func(name string, x *ast.CallExpr) bool {
			return isNoGC(name, x) && !(g.open && isEntry(name))
		}, "LeaveNoGC", "Exit", "ExitTo")
		if g.within != nil {
			quiet = g.within(b)
		}
		deferred := map[*ast.CallExpr]bool{}
		ast.Inspect(b, func(n ast.Node) bool {
			if _, ok := n.(*ast.FuncLit); ok {
				return false
			}
			if d, ok := n.(*ast.DeferStmt); ok {
				deferred[d.Call] = true
			}
			x, ok := n.(*ast.CallExpr)
			if l, _ := n.(*ast.RangeStmt); l != nil && isFunc(g.info.Types[l.X].Type) {
				// The iterator is called, over the whole loop.
				x, ok = &ast.CallExpr{Fun: l.X, Lparen: l.X.End(), Rparen: l.X.End()}, true
			}
			if !ok {
				return true
			}
			c := &callSite{in: f, expr: x, quiet: !g.loud && quiet.has(x) && !deferred[x], deferred: deferred[x]}
			g.byCall[x] = c
			f.calls = append(f.calls, c)
			if !g.callees(c, sinks) {
				return true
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
			if cut[hostsCode] && strings.Contains(c.sink, hostsCode) && (g.mayHold == nil || !g.mayHold(c)) {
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
			if !c.quiet && (g.reasoned == nil || !g.reasoned(c, f)) {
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
	return name == "enterHost" || name == "EnterEntry" || name == "EnterGuard" || name == "EnterFound"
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
		if t := g.info.Types[a].Type; t != nil && types.IsInterface(t) && !types.Identical(t, errorType) && t.String() != "reflect.Type" {
			return true
		}
	}
	return false
}

// collectTurns notes of each iterator that a function ranges over that what it is given
// to call is the function's own loop.
func (g *graph) collectTurns(file *ast.File) {
	var in []*fn
	var visit func(n ast.Node) bool
	inside := func(f *fn, b *ast.BlockStmt) {
		in = append(in, f)
		ast.Inspect(b, visit)
		in = in[:len(in)-1]
	}
	visit = func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncDecl:
			if x.Body != nil {
				inside(g.byObj[g.info.Defs[x.Name]], x.Body)
			}
			return false
		case *ast.FuncLit:
			inside(g.byLit[x], x.Body)
			return false
		case *ast.RangeStmt:
			if !isFunc(g.info.Types[x.X].Type) {
				break
			}
			s := g.valueOf(x.X)
			l := byName(s.fns)
			if s.open {
				l = append(l, g.like(g.info.Types[x.X].Type)...)
			}
			for _, t := range l {
				if len(t.params) == 1 {
					g.turns[t.params[0]] = append(g.turns[t.params[0]], in[len(in)-1])
				}
			}
			clear(g.comes) // which know nothing of the turns
			clear(g.sets)
		}
		return true
	}
	ast.Inspect(file, visit)
}
