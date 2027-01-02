package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"sort"
	"strings"
)

// This file finds what each call calls. A call of a function or a method calls that; one of
// an interface's method, that method of every type which has the interface; one of a value,
// what is seen to be assigned to the variable, field or parameter, and where something may
// come to it unseen, every function that is made a value of its type anywhere. A call of
// which this finds nothing is among the graph's lost ones, and never one that calls nothing.

// modulePath is what the paths of the module's packages begin with.
const modulePath = "github.com/go-quickjs/go-quickjs"

// A quietCall is a call for which placed has a reason, and what else is found that it may
// call: that is to come to no collection.
type quietCall struct {
	c   *callSite
	fns []*fn
}

// A lostCall is a call of which it is not known what it calls.
type lostCall struct {
	in  *fn
	pos token.Pos
	why string
}

// String is l by its function and what it calls, with no line: a list of them stays as it
// is while the code round them moves.
func (l lostCall) String() string { return l.in.name + ": " + l.why }

// A taking is a function that is made a value, and the type it has there.
type taking struct {
	sig *types.Signature
	f   *fn
}

// called is the signature of what is called, by a value of a named function type or of a
// type parameter's too. It is nil where that is a type, which is converted to, or one of
// the language's own.
func called(t types.TypeAndValue) *types.Signature {
	if !t.IsValue() {
		return nil
	}
	return signature(t.Type)
}

// signature is that of a function type, or of what a type parameter may be, or nil.
func signature(t types.Type) *types.Signature {
	if t == nil {
		return nil
	}
	p, ok := types.Unalias(t).(*types.TypeParam)
	if !ok {
		s, _ := t.Underlying().(*types.Signature)
		return s
	}
	var in func(t types.Type) *types.Signature
	in = func(t types.Type) *types.Signature {
		if u, ok := t.(*types.Union); ok {
			for i := range u.Len() {
				if s := in(u.Term(i).Type()); s != nil {
					return s
				}
			}
			return nil
		}
		i, ok := t.Underlying().(*types.Interface)
		if !ok {
			return signature(t)
		}
		for j := range i.NumEmbeddeds() {
			if s := in(i.EmbeddedType(j)); s != nil {
				return s
			}
		}
		return nil
	}
	return in(p.Constraint())
}

// namedFunc is t's name where it is a named function type, or nil.
func namedFunc(t types.Type) *types.TypeName {
	if t == nil || !isFunc(t) {
		return nil
	}
	if n, ok := types.Unalias(t).(*types.Named); ok {
		return n.Obj()
	}
	return nil
}

// flows is one walk of a file for what comes to each function variable, field and
// parameter, what is made a value of each named function type, and which functions are
// made values at all.
type flowWalk struct {
	*graph
	results []*types.Tuple    // of the functions round what is looked at
	callee  map[ast.Expr]bool // what is called, and so is not made a value
}

func (g *graph) collectFlows(file *ast.File) {
	w := &flowWalk{graph: g, callee: map[ast.Expr]bool{}}
	ast.Inspect(file, w.visit)
}

// place is somewhere a value comes to: a variable, a field or a parameter, or an element
// with no object of its own.
type place struct {
	o types.Object
	t types.Type
}

func (w *flowWalk) placeOf(e ast.Expr) place {
	p := place{w.object(e), w.info.Types[e].Type}
	if p.t == nil && p.o != nil {
		p.t = p.o.Type()
	}
	return p
}

// into notes that e comes to p.
func (w *flowWalk) into(p place, e ast.Expr) {
	if signature(p.t) == nil || w.info.Types[e].IsNil() {
		return
	}
	if p.o != nil {
		w.flows[p.o] = append(w.flows[p.o], e)
	}
	if n := namedFunc(p.t); n != nil && namedFunc(w.info.Types[e].Type) != n {
		w.named[n] = append(w.named[n], e)
	}
	if _, ok := types.Unalias(p.t).(*types.TypeParam); ok {
		w.anyNamed = true // of whatever type it is
	}
}

// unseen notes that a value of type from, which may be nil, comes to p in a way that is
// not followed.
func (w *flowWalk) unseen(p place, from types.Type) {
	if p.o != nil {
		w.given[p.o] = true
	}
	if n := namedFunc(p.t); n != nil && namedFunc(from) != n {
		w.loose[n] = true
	}
}

// assign notes what comes to each of the places: a value each, or the results of one.
func (w *flowWalk) assign(to []place, values []ast.Expr) {
	switch {
	case len(to) == len(values):
		for i, e := range values {
			w.into(to[i], e)
		}
	case len(values) == 1:
		if x, ok := unparen(values[0]).(*ast.CallExpr); ok && w.isAnothers(x) {
			for _, p := range to {
				w.into(p, x)
			}
			return
		}
		from, _ := w.info.Types[values[0]].Type.(*types.Tuple)
		for i, p := range to {
			if from != nil && i < from.Len() {
				w.unseen(p, from.At(i).Type())
			} else {
				w.unseen(p, nil)
			}
		}
	}
}

func (w *flowWalk) inside(sig types.Type, b *ast.BlockStmt) {
	w.results = append(w.results, sig.Underlying().(*types.Signature).Results())
	ast.Inspect(b, w.visit)
	w.results = w.results[:len(w.results)-1]
}

func (w *flowWalk) visit(n ast.Node) bool {
	g := w.graph
	switch x := n.(type) {
	case *ast.FuncDecl:
		if x.Body != nil {
			w.inside(g.info.Defs[x.Name].Type(), x.Body)
		}
		return false
	case *ast.FuncLit:
		if !w.callee[x] {
			g.take(g.byLit[x], g.info.Types[x].Type)
		}
		w.inside(g.info.Types[x].Type, x.Body)
		return false
	case *ast.ReturnStmt:
		var to []place
		for v := range w.results[len(w.results)-1].Variables() {
			to = append(to, place{v, v.Type()})
		}
		w.assign(to, x.Results)
	case *ast.CallExpr:
		w.call(x)
	case *ast.AssignStmt:
		var to []place
		for _, l := range x.Lhs {
			to = append(to, w.placeOf(l))
		}
		w.assign(to, x.Rhs)
	case *ast.ValueSpec:
		var to []place
		for _, l := range x.Names {
			to = append(to, w.placeOf(l))
		}
		w.assign(to, x.Values)
	case *ast.RangeStmt:
		for _, e := range []ast.Expr{x.Key, x.Value} {
			if e != nil {
				p := w.placeOf(e)
				w.unseen(p, elementOf(g.info.Types[x.X].Type))
			}
		}
	case *ast.SendStmt:
		if t, ok := w.placeOf(x.Chan).t.Underlying().(*types.Chan); ok {
			w.into(place{nil, t.Elem()}, x.Value)
		}
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			if p := w.placeOf(x.X); signature(p.t) != nil {
				w.unseen(p, p.t) // by its address
			}
		}
	case *ast.CompositeLit:
		t := g.info.Types[x].Type.Underlying()
		if p, ok := t.(*types.Pointer); ok { // &T{…} in a literal, T left out
			t = p.Elem().Underlying()
		}
		for i, e := range x.Elts {
			kv, _ := e.(*ast.KeyValueExpr)
			if kv != nil {
				e = kv.Value
			}
			switch t := t.(type) {
			case *types.Struct:
				if kv != nil {
					w.into(w.placeOf(kv.Key), e)
				} else {
					w.into(place{origin(t.Field(i)), t.Field(i).Type()}, e)
				}
			case interface{ Elem() types.Type }: // an array's, a slice's or a map's
				w.into(place{nil, t.Elem()}, e)
			}
		}
	case *ast.SelectorExpr:
		if f, ok := g.info.Uses[x.Sel].(*types.Func); ok && !w.callee[x] {
			for _, t := range g.methods(f) {
				g.take(t, g.info.Types[x].Type)
			}
		}
		ast.Inspect(x.X, w.visit)
		return false
	case *ast.Ident:
		if f, ok := g.info.Uses[x].(*types.Func); ok && !w.callee[x] {
			if t := g.byObj[f.Origin()]; t != nil {
				g.take(t, f.Type()) // an instance's, where it is one
			}
		}
	}
	return true
}

// call notes what a call's operands come to.
func (w *flowWalk) call(x *ast.CallExpr) {
	g := w.graph
	for e := unparen(x.Fun); ; { // f of f[T](…) too
		w.callee[e] = true
		if i, ok := e.(*ast.IndexExpr); ok && g.object(e) != nil {
			e = unparen(i.X)
		} else if i, ok := e.(*ast.IndexListExpr); ok {
			e = unparen(i.X)
		} else {
			break
		}
	}
	t := g.info.Types[x.Fun]
	switch {
	case t.IsType():
		w.into(place{nil, t.Type}, x.Args[0])
		if p, ok := t.Type.Underlying().(*types.Pointer); ok {
			w.unseen(place{nil, p.Elem()}, nil) // what stands at an address
		}
		return
	case t.IsBuiltin():
		if s, ok := t.Type.(*types.Signature); ok && s.Variadic() && x.Ellipsis == 0 { // append
			if l, ok := s.Params().At(s.Params().Len() - 1).Type().(*types.Slice); ok {
				for _, a := range x.Args[1:] {
					w.into(place{nil, l.Elem()}, a)
				}
			}
		}
		return
	}
	sig := called(t)
	if sig == nil {
		return
	}
	n := sig.Params().Len()
	var to []place
	for i := range max(n, len(x.Args)) {
		if n == 0 {
			break
		}
		t := sig.Params().At(min(i, n-1)).Type()
		if s, ok := t.(*types.Slice); ok && sig.Variadic() && i >= n-1 && x.Ellipsis == 0 {
			t = s.Elem()
		}
		to = append(to, place{nil, t})
	}
	if sig.Variadic() && len(x.Args) == n-1 {
		to = to[:n-1]
	}
	w.assign(to, x.Args)
	if len(x.Args) == 0 {
		return
	}
	for _, f := range g.direct(x) {
		for i, v := range f.params {
			switch j := i + g.shift(x); {
			case signature(v.Type()) == nil:
			case len(x.Args) == 1 && len(to) > 1:
				g.given[v] = true // one of a call's results
			case j < len(x.Args):
				g.flows[v] = append(g.flows[v], x.Args[j])
			}
		}
	}
}

// shift is 1 where x calls a method by its type, whose first operand is the receiver.
func (g *graph) shift(x *ast.CallExpr) int {
	if s, ok := unparen(x.Fun).(*ast.SelectorExpr); ok {
		if sel := g.info.Selections[s]; sel != nil && sel.Kind() == types.MethodExpr {
			return 1
		}
	}
	return 0
}

// operands are what x is given, each at one more than its number among the callee's
// parameters: the first is the receiver, or nil.
func (g *graph) operands(x *ast.CallExpr) []ast.Expr {
	if g.shift(x) == 1 {
		return x.Args
	}
	return append([]ast.Expr{g.receiver(x)}, x.Args...)
}

// direct are the functions that x calls by their names, those of an interface's method
// among them, with a body or not.
func (g *graph) direct(x *ast.CallExpr) []*fn {
	switch e := unparen(x.Fun).(type) {
	case *ast.FuncLit:
		return []*fn{g.byLit[e]}
	default:
		if f, ok := g.object(e).(*types.Func); ok {
			return g.methods(f)
		}
	}
	return nil
}

// A methodSet is what the method of an interface may be.
type methodSet struct {
	fns  []*fn
	host bool // and a type's that has it from an interface whose value may be the host's
}

// methods is f's function, or where f is an interface's method that of each type which has
// the interface.
func (g *graph) methods(f *types.Func) []*fn {
	if t := g.byObj[f.Origin()]; t != nil {
		return []*fn{t}
	}
	return g.methodsOf(f).fns
}

// methodsOf are those of an interface's method f. A type may have it from an interface that
// it has inside of it, and that one's are f's too.
func (g *graph) methodsOf(f *types.Func) *methodSet {
	if s := g.having[f]; s != nil {
		return s
	}
	s := &methodSet{}
	fns := map[*fn]bool{}
	for l, seen := []*types.Func{f}, map[*types.Func]bool{f: true}; len(l) > 0; {
		f := l[0]
		l = l[1:]
		r := f.Type().(*types.Signature).Recv()
		if r == nil || !types.IsInterface(r.Type()) {
			continue
		}
		i := r.Type().Underlying().(*types.Interface)
		for _, t := range g.declared {
			p := types.NewPointer(t)
			if t.TypeParams().Len() == 0 {
				if !types.Implements(p, i) {
					continue
				}
			} else if !hasNames(p, i) {
				continue // of a generic type only the names are compared
			}
			o, _, _ := types.LookupFieldOrMethod(p, false, f.Pkg(), f.Name())
			m, ok := o.(*types.Func)
			if !ok || seen[m] {
				continue
			}
			seen[m] = true
			if t := g.byObj[m.Origin()]; t != nil {
				fns[t] = true
				continue
			}
			if r := m.Type().(*types.Signature).Recv(); r != nil && types.IsInterface(r.Type()) && g.hosts(r.Type()) {
				s.host = true
			}
			l = append(l, m)
		}
	}
	s.fns = byName(fns)
	g.having[f] = s
	return s
}

func hasNames(t types.Type, i *types.Interface) bool {
	for m := range i.Methods() {
		o, _, _ := types.LookupFieldOrMethod(t, false, m.Pkg(), m.Name())
		if _, ok := o.(*types.Func); !ok {
			return false
		}
	}
	return true
}

func elementOf(t types.Type) types.Type {
	if t == nil {
		return nil
	}
	if e, ok := t.Underlying().(interface{ Elem() types.Type }); ok {
		return e.Elem()
	}
	return nil
}

// take notes that f is made a value of type t.
func (g *graph) take(f *fn, t types.Type) {
	if sig := signature(t); f != nil && sig != nil {
		g.taken[f] = true
		g.takings = append(g.takings, taking{sig, f})
	}
}

// values are the functions o may hold: what comes to it, and what comes to those it has a
// value of, however they stand to one another.
func (g *graph) values(o types.Object) *valueSet {
	if s := g.sets[o]; s != nil {
		return s
	}
	s := newValueSet()
	s.from = []types.Object{o}
	g.sets[o] = g.whole(s)
	return s
}

// valueOf is what e may be.
func (g *graph) valueOf(e ast.Expr) *valueSet {
	s := newValueSet()
	g.addValue(s, e)
	return g.whole(s)
}

// whole adds to s what those have that it is from, and gives s.
func (g *graph) whole(s *valueSet) *valueSet {
	seen := map[types.Object]bool{}
	for len(s.from) > 0 {
		o := s.from[len(s.from)-1]
		s.from = s.from[:len(s.from)-1]
		if seen[o] {
			continue
		}
		seen[o] = true
		t := g.comes[o]
		if t == nil {
			t = g.comesTo(o)
			g.comes[o] = t
		}
		for f := range t.fns {
			s.fns[f] = true
		}
		s.open, s.other, s.host, s.far = s.open || t.open, s.other || t.other, s.host || t.host, s.far || t.far
		s.from, s.never = append(s.from, t.from...), append(s.never, t.never...)
	}
	return s
}

// comesTo is what comes to o by itself, and from which others.
func (g *graph) comesTo(o types.Object) *valueSet {
	s := newValueSet()
	v, _ := o.(*types.Var)
	f := g.paramOf[o]
	switch {
	case v != nil && !g.pkgs[v.Pkg()] && !v.IsField() && v.Pkg() != nil && v.Parent() == v.Pkg().Scope():
		s.other = true // another package's own, as its functions are
	case len(g.flows[o]) == 0 && !g.given[o] && len(g.turns[o]) == 0:
		// A field or variable of the package's own to which nothing comes is nil, unless
		// it is there for the packages outside, and those are not read.
		s.open = v == nil || !g.pkgs[v.Pkg()] || !v.IsField() && !g.global(v) || len(g.pkgs) == 1 && v.Exported()
		if !s.open {
			s.never = []types.Object{o}
		}
	}
	s.open = s.open || g.given[o]
	// What a function is given that is called as a value is not seen, and what the host gives
	// or sets is its own.
	s.open = s.open || f != nil && g.taken[f]
	s.far = f != nil && g.farCalls(f)
	if v != nil && g.exposed(v, f) {
		// Where the packages outside are not read it is they who give and set it.
		s.open, s.host = true, !g.internal(v.Pkg())
	}
	for _, e := range g.flows[o] {
		g.addValue(s, e)
	}
	for _, f := range g.turns[o] {
		s.fns[f] = true
	}
	return s
}

// exposed reports whether v, a parameter of f where that is not nil, can be given or set by
// code that is not read: it is exported, of a package that the host can import, or is what
// a function is given that the packages outside call, where those are not read.
func (g *graph) exposed(v *types.Var, f *fn) bool {
	switch {
	case g.internal(v.Pkg()) && (f == nil || len(g.pkgs) != 1):
		return false
	case f == nil:
		return v.Exported() && (v.IsField() || v.Parent() == v.Pkg().Scope())
	case f.decl == nil || !f.decl.Name.IsExported() || f.decl.Name.Name == "TracePayload":
		return false
	}
	r := f.sig.Recv()
	if r == nil {
		return true
	}
	n, ok := deref(r.Type()).(*types.Named)
	return !ok || n.Obj().Exported()
}

// farCalls reports whether f is a method that a package of the module's calls which is not
// read, by an interface of its own that f's type has.
func (g *graph) farCalls(f *fn) bool {
	if f.decl == nil || f.sig == nil || f.sig.Recv() == nil {
		return false
	}
	if g.asked == nil {
		g.asked = map[string][]*types.Interface{}
		for p := range g.pkgs {
			for _, q := range p.Imports() {
				if g.pkgs[q] || !strings.HasPrefix(q.Path(), modulePath) {
					continue
				}
				for _, n := range q.Scope().Names() {
					if i, ok := q.Scope().Lookup(n).Type().Underlying().(*types.Interface); ok {
						for m := range i.Methods() {
							g.asked[m.Name()] = append(g.asked[m.Name()], i)
						}
					}
				}
			}
		}
	}
	return slices.ContainsFunc(g.asked[f.decl.Name.Name], func(i *types.Interface) bool { return types.Implements(f.sig.Recv().Type(), i) })
}

// internal reports whether q is one that nobody outside of the module can import.
func (p *pkgInfo) internal(q *types.Package) bool {
	return strings.Contains(q.Path()+"/", "/internal/") && !p.public[q.Name()]
}

// isAnothers reports whether x calls a function of another package, which is no method.
func (g *graph) isAnothers(x *ast.CallExpr) bool {
	f, ok := g.object(x.Fun).(*types.Func)
	return ok && !g.pkgs[f.Pkg()] && f.Type().(*types.Signature).Recv() == nil
}

func (g *graph) addValue(s *valueSet, e ast.Expr) {
	switch x := unparen(e).(type) {
	case *ast.FuncLit:
		s.fns[g.byLit[x]] = true
		return
	case *ast.CallExpr:
		if g.info.Types[x.Fun].IsType() {
			g.addValue(s, x.Args[0])
		} else if g.isAnothers(x) {
			s.other = true
			for _, a := range x.Args { // it may call what that was given
				if signature(g.info.Types[a].Type) != nil {
					g.addValue(s, a)
				}
			}
		} else if !g.addResult(s, x) {
			s.open = true
		}
		return
	}
	if g.info.Types[e].IsNil() {
		return
	}
	switch o := g.object(e).(type) {
	case *types.Func:
		l := g.methods(o)
		for _, t := range l {
			s.fns[t] = true
		}
		// Another package's calls nothing of these but what it is given.
		s.other = s.other || len(l) == 0
		s.open = s.open || len(l) == 0 && g.pkgs[o.Pkg()]
		if r := o.Type().(*types.Signature).Recv(); r != nil && types.IsInterface(r.Type()) && (g.hosts(r.Type()) || g.methodsOf(o).host) {
			s.open, s.host = true, true
		}
	case *types.Var:
		s.from = append(s.from, o)
	default:
		s.open = true
	}
}

// addResult has s be from what the call's callee, one of the package's own, returns.
func (g *graph) addResult(s *valueSet, x *ast.CallExpr) bool {
	o, ok := g.object(x.Fun).(*types.Func)
	if !ok {
		return false
	}
	t := g.byObj[o.Origin()]
	if t == nil || t.body() == nil || t.sig.Results().Len() != 1 {
		return false
	}
	s.from = append(s.from, t.sig.Results().At(0))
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

// like are the functions that a value of type t may be, of which no more is known. Of a
// named type they are those that are made one of its values anywhere, where each of them is
// seen, and else, as of a plain one, all that are values of its signature somewhere.
func (g *graph) like(t types.Type) []*fn {
	if n := namedFunc(t); n != nil && g.pkgs[n.Pkg()] && !g.loose[n] && !g.anyNamed {
		s := newValueSet()
		for _, e := range g.named[n] {
			g.addValue(s, e)
		}
		if !g.whole(s).open {
			return byName(s.fns)
		}
	}
	sig := signature(t)
	if sig == nil {
		return nil
	}
	k := types.TypeString(sig, nil)
	l, ok := g.bySig[k]
	if !ok {
		m := map[*fn]bool{}
		for _, t := range g.takings {
			if !m[t.f] && alike(sig.Params(), t.sig.Params()) && alike(sig.Results(), t.sig.Results()) {
				m[t.f] = true
			}
		}
		l = byName(m)
		g.bySig[k] = l
	}
	return l
}

func byName(m map[*fn]bool) []*fn {
	var l []*fn
	for f := range m {
		if f != nil {
			l = append(l, f)
		}
	}
	sort.Slice(l, func(i, j int) bool { return l[i].name < l[j].name })
	return l
}

// alike reports whether the two are the same types, one with a type parameter in it taken
// for the same as any.
func alike(a, b *types.Tuple) bool {
	if a.Len() != b.Len() {
		return false
	}
	for i := range a.Len() {
		x, y := a.At(i).Type(), b.At(i).Type()
		if !types.Identical(x, y) && !hasParam(x) && !hasParam(y) {
			return false
		}
	}
	return true
}

func hasParam(t types.Type) bool {
	switch t := types.Unalias(t).(type) {
	case *types.TypeParam:
		return true
	case *types.Named:
		for a := range t.TypeArgs().Types() {
			if hasParam(a) {
				return true
			}
		}
	case *types.Map:
		return hasParam(t.Key()) || hasParam(t.Elem())
	case *types.Signature:
		for _, l := range []*types.Tuple{t.Params(), t.Results()} {
			for v := range l.Variables() {
				if hasParam(v.Type()) {
					return true
				}
			}
		}
	case interface{ Elem() types.Type }:
		return hasParam(t.Elem())
	}
	return false
}

// hosts reports whether a type of the host's may be in an interface of type t: one of the
// language's or of Go's library, or one that the host can name, all of whose methods it can
// have.
func (g *graph) hosts(t types.Type) bool {
	if n, ok := types.Unalias(t).(*types.Named); ok {
		p := n.Obj().Pkg()
		if p == nil || !strings.HasPrefix(p.Path(), modulePath) {
			return true
		}
		if g.internal(p) || !n.Obj().Exported() {
			return false
		}
	}
	for m := range t.Underlying().(*types.Interface).Methods() {
		if !m.Exported() {
			return false
		}
	}
	return true
}

// ofItsOwn are those of the methods l that a value in f can have.
func (g *graph) ofItsOwn(f *fn, l []*fn) []*fn {
	return slices.DeleteFunc(slices.Clone(l), func(m *fn) bool { return m.pkg != f.pkg && g.isGivenAway(m) })
}

// isGivenAway reports whether m is a method of a type with a name of its package's own,
// each value of which is made as an argument for a function of a package that the graph has
// not: nobody but that one, and its own package, comes to have one.
func (g *graph) isGivenAway(m *fn) bool {
	if g.givenAway == nil {
		g.givenAway = map[*types.TypeName]bool{}
		var over []ast.Node
		away := func() bool {
			at := len(over) - 1
			up := func() ast.Node { at--; return over[max(at, 0)] }
			lit, ok := up().(*ast.CompositeLit)
			if !ok {
				return false
			}
			var e ast.Expr = lit
			n := up()
			if u, ok := n.(*ast.UnaryExpr); ok && u.Op == token.AND {
				e, n = u, up()
			}
			x, ok := n.(*ast.CallExpr)
			if !ok || !slices.Contains(x.Args, e) {
				return false
			}
			f, ok := g.object(x.Fun).(*types.Func)
			return ok && f.Pkg() != nil && !g.pkgs[f.Pkg()]
		}
		for _, file := range g.files {
			ast.Inspect(file, func(n ast.Node) bool {
				if n == nil {
					over = over[:len(over)-1]
					return true
				}
				over = append(over, n)
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				t, ok := g.info.Uses[id].(*types.TypeName)
				if !ok || t.Exported() || !g.pkgs[t.Pkg()] {
					return true
				}
				for i, o := range over {
					if v, ok := o.(*ast.ValueSpec); ok && len(v.Names) == 1 && v.Names[0].Name == "_" {
						return true // which only asks whether it has an interface
					}
					if f, ok := o.(*ast.FuncDecl); ok && i+1 < len(over) && over[i+1] == ast.Node(f.Recv) {
						return true
					}
				}
				if was, seen := g.givenAway[t]; !seen || was {
					g.givenAway[t] = away()
				}
				return true
			})
		}
	}
	if m.decl == nil || m.decl.Recv == nil {
		return false
	}
	o, ok := g.info.Defs[m.decl.Name].(*types.Func)
	if !ok {
		return false
	}
	t := o.Type().(*types.Signature).Recv().Type()
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := types.Unalias(t).(*types.Named)
	return ok && g.givenAway[n.Obj()]
}

// isSentinel reports whether e is an error that a package has in a variable of its own, to
// be compared with: it is that package's, and has a text.
func (g *graph) isSentinel(e ast.Expr) bool {
	v, ok := g.object(e).(*types.Var)
	return ok && v.Pkg() != nil && v.Parent() == v.Pkg().Scope() && types.Identical(v.Type(), errorType)
}

// saysQuiet reports whether x's line has a note that what it calls of an interface runs
// no script, and takes the note for one that is needed.
func (g *graph) saysQuiet(x *ast.CallExpr) bool {
	at := g.at(x.Pos())
	if _, ok := g.noScript[at]; !ok {
		return false
	}
	g.quietBy[at] = true
	return true
}

// callees finds what c calls, and reports whether that is so of c's function too: not
// where that calls what it was given itself, which is its callers' call.
func (g *graph) callees(c *callSite, sinks map[string]bool) bool {
	f, x := c.in, c.expr
	t := g.info.Types[x.Fun]
	if t.IsType() || t.IsBuiltin() {
		return true
	}
	name := types.ExprString(x.Fun)
	// lost: nothing says what c calls. Unless a reason is given for it to be nothing of the
	// engine's, it is taken for the host's code, which may do anything.
	known := func(of string, fns ...*fn) bool {
		if one := f.name + ": " + name; placed[one] != "" {
			of = one
		}
		if placed[of] == "" {
			return false
		}
		g.used[of] = true
		g.quietly = append(g.quietly, quietCall{c, fns})
		return true
	}
	lost := func(of, why string) {
		if known(of) {
			return
		}
		c.sink = hostsCode + " " + name
		g.lost = append(g.lost, lostCall{f, x.Pos(), why})
	}
	if called(t) == nil {
		lost(name, name+" is neither a function, a type nor one of the language's own")
		return true
	}
	add := func(l ...*fn) {
		for _, t := range l {
			if !slices.Contains(c.to, t) {
				c.to = append(c.to, t)
			}
		}
	}
	// value adds what e may be, which c calls or gives to what calls it.
	value := func(e ast.Expr) {
		if g.info.Types[e].IsNil() {
			return
		}
		s := g.valueOf(e)
		add(byName(s.fns)...)
		of, text := typeString(g.info.Types[e].Type), types.ExprString(e)
		v, _ := g.object(e).(*types.Var)
		if one := f.name + ": " + text; placed[one] != "" {
			of = one
		}
		if s.empty() && slices.ContainsFunc(s.never, func(o types.Object) bool { return !g.testSets[o.Name()] }) {
			lost(of, text+" is a function that nothing sets")
		} else if s.empty() {
			for _, o := range s.never {
				g.hooks[o]++
			}
		}
		if !s.open {
			return
		}
		if placed[of] == "" || of == typeString(g.info.Types[e].Type) {
			add(g.like(g.info.Types[e].Type)...)
		}
		if g.outside(f) && g.saysQuiet(x) {
			c.to = nil
		} else if (s.host || g.outside(f) || v != nil && hostCode[v.Name()]) && !known(of, c.to...) {
			c.sink = hostsCode + " " + text
		} else if len(c.to) == 0 && !s.other || s.far {
			lost(of, text+" is a function of which none is known")
		}
	}
	o, ok := g.object(x.Fun).(*types.Func)
	if !ok {
		v, _ := g.object(x.Fun).(*types.Var)
		if callsHosts[f.name] != "" {
			c.sink, c.own = name+" of the host's", true // as reflect's Call (asksHost)
			return true
		}
		value(x.Fun)
		return v == nil || f.decl == nil || g.taken[f] || !slices.Contains(f.params, v)
	}
	r := o.Type().(*types.Signature).Recv()
	switch {
	case g.byObj[o.Origin()] != nil:
		t := g.byObj[o.Origin()]
		add(t)
		if t.body() == nil && !sinks[t.name] {
			of := t.name
			if s := t.sig; s.Recv() == nil && s.Params().Len() == 0 && s.Results().Len() == 1 && types.Identical(s.Results().At(0).Type(), types.Typ[types.Uintptr]) {
				of = "func() uintptr"
			}
			if strings.HasPrefix(of, "layoutPad") {
				of = "layoutPad"
			}
			lost(of, t.name+" has no body")
		}
	case r != nil && types.IsInterface(r.Type()):
		if s, ok := ast.Unparen(x.Fun).(*ast.SelectorExpr); ok && g.isSentinel(s.X) || g.saysQuiet(x) {
			break
		}
		add(g.ofItsOwn(f, g.methods(o))...)
		if known(typeString(r.Type()), c.to...) {
		} else if g.hosts(r.Type()) || g.methodsOf(o).host || g.outside(f) && len(c.to) == 0 {
			c.sink = hostsCode + " " + typeName(r.Type()) + "." + o.Name()
		} else if len(c.to) == 0 {
			lost(typeString(r.Type()), typeString(r.Type())+"."+o.Name()+" is an interface's, which no type has")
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
		var asked []*fn
		if k := g.keptBy(o); len(k) != 0 && !known(n[strings.LastIndex(n, ".")+1:]) {
			asked = k
		}
		asks := g.asksHost(n, x) || g.outside(f) && r != nil && keepsHosts(r.Type())
		for i, a := range x.Args {
			if signature(g.info.Types[a].Type) != nil {
				value(a)
				continue
			}
			if g.isSentinel(a) {
				continue
			}
			l, hosts := g.mayAsk(o, i, a)
			asked = append(asked, g.ofItsOwn(f, l)...)
			asks = asks || hosts && !known(typeString(g.info.Types[a].Type))
		}
		if (asks || len(asked) != 0) && g.saysQuiet(x) {
			return true
		}
		if asks {
			c.sink, c.own = n+" of the host's", !(r != nil && keepsHosts(r.Type()))
		}
		add(asked...)
		return true
	}
	// What those call themselves of what they are given, they call here.
	for _, t := range slices.Clone(c.to) {
		for i, v := range t.params {
			if j := i + g.shift(x); signature(v.Type()) != nil && j < len(x.Args) && len(x.Args) >= len(t.params) && g.calls(t, v) {
				value(x.Args[j])
			}
		}
	}
	return true
}

// mayAsk are the methods that another package's function o may call of a, its i-th operand,
// which it is given as an interface: that one's, and where it has none those by which a
// value is printed, compared or encoded. hosts reports whether one of the host's may be
// among them.
func (g *graph) mayAsk(o *types.Func, i int, a ast.Expr) (l []*fn, hosts bool) {
	sig := o.Type().(*types.Signature)
	n := sig.Params().Len()
	if n == 0 {
		return nil, false
	}
	p := sig.Params().At(min(i, n-1)).Type()
	if s, ok := p.(*types.Slice); ok && sig.Variadic() && i >= n-1 {
		p = s.Elem()
	}
	t := g.info.Types[a].Type
	in, ok := p.Underlying().(*types.Interface)
	if _, param := types.Unalias(p).(*types.TypeParam); !ok || param || t == nil {
		return nil, false
	}
	var names []string
	for m := range in.Methods() {
		names = append(names, m.Name())
	}
	if o.Pkg() != nil && (len(names) == 0 || types.Identical(p, errorType)) {
		switch o.Pkg().Path() {
		case "fmt", "log", "log/slog":
			names = append(names, "Error", "String", "Format", "GoString")
		case "errors":
			names = []string{"Unwrap", "Is", "As"}
		case "reflect", "sync/atomic": // which keep it, or look at its type
		default:
			if strings.HasPrefix(o.Pkg().Path(), modulePath) {
				break // one of the module's own, which asks what its interfaces say
			}
			names = append(names, "Error", "String", "MarshalJSON", "MarshalText")
		}
	}
	// What an interface has in it may be of any type that it takes.
	of := []types.Type{t}
	if i, ok := t.Underlying().(*types.Interface); ok {
		for _, d := range g.declared {
			if p := types.NewPointer(d); d.TypeParams().Len() == 0 && types.Implements(p, i) || d.TypeParams().Len() != 0 && hasNames(p, i) {
				of = append(of, p)
			}
		}
	}
	if _, ok := t.Underlying().(*types.Interface); ok {
		hosts = len(names) != 0 && g.hosts(t)
	}
	for _, n := range names {
		for _, t := range of {
			if m, _, _ := types.LookupFieldOrMethod(t, true, o.Pkg(), n); m != nil {
				if m, ok := m.(*types.Func); ok {
					l = append(l, g.methods(m)...)
				}
			}
		}
	}
	return l, hosts
}

// keptBy are the functions put into the fields of the types of o's package, another's, which
// may call them in any of its own. Package heap's are held by a test (heapCalls).
func (g *graph) keptBy(o *types.Func) []*fn {
	if g.kept == nil {
		g.kept = map[*types.Package][]*fn{}
		for o := range g.flows {
			if v, ok := o.(*types.Var); ok && v.IsField() && !g.pkgs[v.Pkg()] && v.Pkg().Name() != "heap" {
				g.kept[v.Pkg()] = append(g.kept[v.Pkg()], byName(g.values(v).fns)...)
			}
		}
	}
	return slices.Clone(g.kept[o.Pkg()])
}

// keepsHosts reports whether a value of type t, of Go's library, may have code of the host's
// in it: a function, or what an interface has.
func keepsHosts(t types.Type) bool {
	n, ok := deref(t).(*types.Named)
	if !ok || n.Obj().Pkg() == nil || strings.HasPrefix(n.Obj().Pkg().Path(), modulePath) {
		return false
	}
	switch n.Obj().Pkg().Path() {
	case "reflect", "sync", "sync/atomic", "time": // which keep a value and ask it nothing
		return false
	}
	was := map[types.Type]bool{}
	var in func(t types.Type) bool
	in = func(t types.Type) bool {
		if was[t] {
			return false
		}
		was[t] = true
		switch t := t.Underlying().(type) {
		case *types.Signature:
			return true
		case *types.Interface:
			return !types.Identical(t, errorType.Underlying())
		case *types.Struct:
			for v := range t.Fields() {
				if in(v.Type()) {
					return true
				}
			}
		case interface{ Elem() types.Type }:
			return in(t.Elem())
		}
		return false
	}
	return in(n)
}

// callsHosts are the functions whose calls of a function that they have as a value are of one
// the host gave, as reflect's Call is: it may do anything. That one of the engine's has the
// same type says nothing of them. What the engine's own packages give a script to call is
// asked itself, as the host's is not.
var callsHosts = map[string]string{
	"quickjs.callListed": "the function that wrapGoFunc was given, by its type",
}

// placed are what is called of which none is found, and why that is nothing of the engine's
// and none of the host's: a type, a function with no body in Go or what stands in the call.
var placed = map[string]string{
	"func() uintptr": "the address of a routine, and assembly that calls nothing",
	"layoutPad":      "a layout's pad, which is never run",
	"reflect.Type":   "Go's own",
	// Methods of the WebAssembly engine's, which has functions of the bridge's to call.
	"MemoryFootprint": "it counts bytes",
	"ExnRef":          "it makes a reference of it",
	"RefFootprint":    "it counts bytes",
	"Frames":          "it copies the frames that were noted",
	// Payloads of the WebAssembly packages', which have no runtime to enter there.
	"vm.HostSized":  "it counts bytes",
	"vm.HostFramer": "it gives the frames that were noted",
	"vm.HostHeld":   "it counts who holds memory, and has Go keep it or free it",
	// The heap's and the collector's, which look at what they are given.
	"func(unsafe.Pointer, uintptr)":       "it notes where memory of Go's lies",
	"func(heap.Ref) bool":                 "the collector's answer",
	"func(heap.RecordTable, uint32) bool": "the collector's answer",
	"func(heap.Payload)":                  "it looks at a payload",
	// The clock of a compile's times, and what the tools and the tests of this module have
	// the JIT call: none has the runtime.
	"func() time.Duration":                    "a clock's",
	"func(vm.jitHeldDone)":                    "the tests' look at what a compile has read",
	"func(vm.JITTierEvent)":                   "a tool's",
	"func(vm.JITFunction, *mir.Code, error)":  "a test's",
	"Runtime.gcMarking: f":                    "a test's answer",
	"Runtime.jitCodeHook$1: h":                "a tool's (JITCodeHook)",
	"Runtime.jitBLInstall: h":                 "a tool's (JITBaselineHook)",
	"func(*date.Environment, float64) string": "a method of the date's environment, which is of Go's values",
}

// typeString is t with its packages by their names, and a signature with no names in it.
func typeString(t types.Type) string {
	if s, ok := types.Unalias(t).(*types.Signature); ok {
		bare := func(l *types.Tuple) *types.Tuple {
			var vs []*types.Var
			for v := range l.Variables() {
				vs = append(vs, types.NewParam(token.NoPos, nil, "", v.Type()))
			}
			return types.NewTuple(vs...)
		}
		t = types.NewSignatureType(nil, nil, nil, bare(s.Params()), bare(s.Results()), s.Variadic())
	}
	return types.TypeString(t, func(p *types.Package) string { return p.Name() })
}

// unset are the functions called that nothing sets but a file which is not in the build,
// and how many calls there are of them.
func (g *graph) unset() (l []string, n int) {
	for o, m := range g.hooks {
		n += m
		l = append(l, o.Name()+" is set by a test or another build")
	}
	sort.Strings(l)
	return slices.Compact(l), n
}

// lostCalls are the graph's lost calls, each once, in their order.
func (g *graph) lostCalls() []string {
	var l []string
	for _, c := range g.lost {
		if s := c.String(); !strings.Contains(s, "\n") {
			l = append(l, s)
		} else {
			l = append(l, strings.Join(strings.Fields(s), " "))
		}
	}
	sort.Strings(l)
	return l
}
