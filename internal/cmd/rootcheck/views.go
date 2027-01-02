package main

import (
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Views: text read where it lies.
//
// A view is a Go string or slice over a string of the engine's heap, made
// without a copy (Runtime.strFlatView). The collector finds the string by a
// view in a word of the goroutine's stack, as it finds one by a reference
// there; from Go's heap it does not, and the string freed, the view reads
// whatever is made in its place. So a view may be in a function's variables
// and those of what it calls, and nowhere else.
//
// checkViews follows what the sources give through variables, calls and
// results, without regard to the order of statements, and reports where it
// goes to memory that outlives them: a field reached through a pointer, a map,
// a slice's elements, a package variable, a channel, a closure or a literal
// the compiler puts on the heap, or a call that keeps it. What a function of
// another package does with an argument is what the compiler says of it
// ("leaking param").

// viewRules is what checkViews asks of a package.
type viewRules struct {
	// sources are the functions that give a view, by name or Type.name,
	// those of other packages with the package's name before.
	sources map[string]bool
	// reads are functions the compiler or this check says keep an argument
	// and that do not keep its text, with the reason.
	reads map[string]string
	// carriers are the structs passed by address with views in them, with the
	// reason that they are in a function's variables, which this holds too.
	carriers map[string]string
	// kept are places -- Type.field, or a function's name for all in it --
	// where a view is in order, with the reason.
	kept map[string]string
}

// vmViewRules are package vm's.
func vmViewRules() viewRules {
	return viewRules{
		sources: set("Runtime.strFlatView", "Runtime.strFlatViewSlow", "Runtime.strBorrowGo", "textBytes",
			"heap.Refs.FlatText", "heap.Refs.FlatASCII", "heap.Heap.StringFlatView", "heap.Heap.StringFlatASCII",
			"heap.Heap.StringFlatUnits", "heap.Heap.FlattenAndView",
			// Its code units, likewise.
			"Runtime.strUnits", "Runtime.strCodeUnits", "Runtime.strBorrowUnits16", "heap.Heap.Units16View", "heap.Heap.CachedUnits16View"),
		reads: map[string]string{
			"Runtime.throwTypeError":               "formats it into a text of its own",
			"atomTable.internCopy":                 "copies it for a new atom",
			"slices.Clone":                         "copies it",
			"regexp.Regexp.MatchCheckedInto":       "as MatchASCIICheckedInto",
			"regexp.Regexp.SearchCheckedInto":      "as MatchASCIICheckedInto",
			"strings.Compare":                      "compares, in assembly",
			"regexp.Regexp.MatchASCIICheckedInto":  "the pattern's matcher has it for the match, in which nothing is collected, as its caller has",
			"regexp.Regexp.SearchASCIICheckedInto": "as MatchASCIICheckedInto",
		},
		carriers: map[string]string{
			"subject": "a match's subject, its caller's",
		},
		kept: map[string]string{
			"captureReplacement.j": "in a section without collections, or while the result is written, which runs no script",
		},
	}
}

// labels is what an expression may hold: bit 0 a view, bit i+1 what parameter
// i, the receiver first, held at the call.
type labels uint64

// viewFn is a function of the package and what is known of it so far.
type viewFn struct {
	decl *ast.FuncDecl
	name string
	// keeps is the parameters it keeps, gives those its results may hold, and
	// into, by parameter, what it stores behind that one.
	keeps, gives labels
	into         map[int]labels
	params       []*types.Var
	why          map[int]string // where it keeps a parameter
}

type viewFinding struct {
	pos  token.Pos
	what string
}

func (f viewFinding) String(p *pkgInfo) string { return p.at(f.pos) + ": " + f.what }

type viewChecker struct {
	p     *pkgInfo
	r     viewRules
	fns   map[types.Object]*viewFn
	held  map[*types.Var]labels
	lits  map[*types.Var][]*ast.FuncLit
	gives map[*ast.FuncLit]labels
	leaks map[string]map[string]leak // by package, by file:line of a function's name
	found map[token.Pos]string
	used  map[string]bool
	fn    *viewFn
	in    *ast.FuncLit
	grew  bool
}

// leak is, by a parameter's name, whether the compiler says it goes to the
// heap (1) or to a result (2).
type leak map[string]int

// checkViews returns the places where p keeps a view, and the rules used.
func checkViews(p *pkgInfo, r viewRules) ([]viewFinding, map[string]bool) {
	c := &viewChecker{p: p, r: r, fns: map[types.Object]*viewFn{}, held: map[*types.Var]labels{},
		lits: map[*types.Var][]*ast.FuncLit{}, gives: map[*ast.FuncLit]labels{},
		leaks: map[string]map[string]leak{}, found: map[token.Pos]string{}, used: map[string]bool{}}
	var fns []*viewFn
	for _, f := range p.files {
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			o := p.info.Defs[fd.Name].(*types.Func)
			fn := &viewFn{decl: fd, name: funcName(o, p.pkg), into: map[int]labels{}, why: map[int]string{}}
			sig := o.Signature()
			if v := sig.Recv(); v != nil {
				fn.params = append(fn.params, v)
			} else {
				fn.params = append(fn.params, nil)
			}
			for i := range sig.Params().Len() {
				fn.params = append(fn.params, sig.Params().At(i))
			}
			for i, v := range fn.params {
				if v != nil && i < 63 && c.mayHold(v.Type()) {
					c.held[v] |= 2 << i
				}
			}
			c.fns[o], fns = fn, append(fns, fn)
		}
	}
	for c.grew = true; c.grew; {
		c.grew = false
		for _, fn := range fns {
			c.fn, c.in = fn, nil
			c.walk(fn.decl.Body)
			if res := fn.decl.Type.Results; res != nil {
				for _, l := range res.List {
					for _, n := range l.Names {
						if v, ok := p.info.Defs[n].(*types.Var); ok {
							c.give(c.held[v])
						}
					}
				}
			}
		}
	}
	var out []viewFinding
	for pos, what := range c.found {
		out = append(out, viewFinding{pos, what})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].pos < out[j].pos })
	return out, c.used
}

// funcName is Type.name or name, after the package's name where that is not of.
func funcName(o *types.Func, of *types.Package) string {
	n := o.Name()
	if v := o.Signature().Recv(); v != nil {
		if t := typeName(v.Type()); t != "" {
			n = t + "." + n
		}
	}
	if o.Pkg() != nil && o.Pkg() != of && o.Pkg().Path() != of.Path() {
		n = o.Pkg().Name() + "." + n
	}
	return n
}

// mayHold reports whether a value of type t may hold a view: text, or what has
// text in it. A pointer to a struct may where that is a carrier; what goes
// behind any other, or to an interface, is found where it goes there, and a
// function's value where it is made.
func (c *viewChecker) mayHold(t types.Type) bool { return c.holds(t, 0) }

func (c *viewChecker) holds(t types.Type, deep int) bool {
	if deep > 4 {
		return false
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Info()&types.IsString != 0 || u.Kind() == types.UnsafePointer
	case *types.Slice:
		if b, ok := u.Elem().Underlying().(*types.Basic); ok {
			return b.Kind() == types.Uint8 || b.Kind() == types.Uint16 || b.Info()&types.IsString != 0
		}
		return c.holds(u.Elem(), deep+1)
	case *types.Array:
		return c.holds(u.Elem(), deep+1)
	case *types.Pointer:
		if b, ok := u.Elem().Underlying().(*types.Basic); ok && b.Kind() == types.Uint8 {
			return true
		}
		return c.r.carriers[typeName(u.Elem())] != ""
	case *types.Struct:
		for i := range u.NumFields() {
			if c.holds(u.Field(i).Type(), deep+1) {
				return true
			}
		}
	}
	return false
}

// put adds l to what v may hold.
func (c *viewChecker) put(v *types.Var, l labels) {
	if v != nil && c.held[v]|l != c.held[v] && c.mayHold(v.Type()) {
		c.held[v] |= l
		c.grew = true
	}
}

func (c *viewChecker) give(l labels) {
	if c.in != nil {
		if c.gives[c.in]|l != c.gives[c.in] {
			c.gives[c.in] |= l
			c.grew = true
		}
	} else if c.fn.gives|l != c.fn.gives {
		c.fn.gives |= l
		c.grew = true
	}
}

// keep is where l goes to memory that is kept: place names it for the rules.
func (c *viewChecker) keep(pos token.Pos, l labels, place, what string) {
	if l == 0 {
		return
	}
	for _, k := range []string{place, c.fn.name} {
		if c.r.kept[k] != "" {
			c.used[k] = true
			return
		}
	}
	if l&1 != 0 && c.found[pos] == "" {
		c.found[pos] = "a view of a string goes to " + what
	}
	if l &^= 1; c.fn.keeps|l != c.fn.keeps {
		for i := range c.fn.params {
			if l>>(i+1)&1 != 0 && c.fn.why[i] == "" {
				c.fn.why[i] = what + " at " + c.p.at(pos)
			}
		}
		c.fn.keeps |= l
		c.grew = true
	}
}

func (c *viewChecker) typeOf(e ast.Expr) types.Type {
	if t := c.p.info.TypeOf(e); t != nil {
		return t
	}
	return types.Typ[types.Invalid]
}

func (c *viewChecker) variable(id *ast.Ident) *types.Var {
	o := c.p.info.Uses[id]
	if o == nil {
		o = c.p.info.Defs[id]
	}
	v, _ := o.(*types.Var)
	return v
}

// of is what e may hold.
func (c *viewChecker) of(e ast.Expr) labels {
	e = ast.Unparen(e)
	if x, ok := e.(*ast.CallExpr); ok {
		return c.call(x)
	}
	if !c.mayHold(c.typeOf(e)) {
		if x, ok := e.(*ast.FuncLit); ok {
			return c.literal(x)
		}
		return 0
	}
	switch x := e.(type) {
	case *ast.Ident:
		if v := c.variable(x); v != nil {
			return c.held[v]
		}
	case *ast.SelectorExpr:
		if s := c.p.info.Selections[x]; s != nil && s.Kind() == types.FieldVal {
			return c.of(x.X)
		}
	case *ast.IndexExpr:
		return c.of(x.X)
	case *ast.SliceExpr:
		return c.of(x.X)
	case *ast.StarExpr:
		return c.of(x.X)
	case *ast.TypeAssertExpr:
		return c.of(x.X)
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			return c.of(x.X)
		}
	case *ast.BinaryExpr:
		// Of texts all empty but one, that one is the sum, not copied.
		if x.Op == token.ADD && !c.longer(x) {
			return c.of(x.X) | c.of(x.Y)
		}
	case *ast.CompositeLit:
		var l labels
		for _, el := range x.Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok {
				l |= c.of(kv.Key) | c.of(kv.Value)
			} else {
				l |= c.of(el)
			}
		}
		if _, m := c.typeOf(x).Underlying().(*types.Map); m || c.p.heapAt[c.p.at(x.Pos())] {
			c.keep(x.Pos(), l, typeName(c.typeOf(x)), "a literal in Go's heap")
		}
		return l
	}
	return 0
}

// longer reports whether one of the operands of the sum e is a text known not
// to be empty.
func (c *viewChecker) longer(e ast.Expr) bool {
	e = ast.Unparen(e)
	if v := c.p.info.Types[e].Value; v != nil && v.Kind() == constant.String {
		return constant.StringVal(v) != ""
	}
	if x, ok := e.(*ast.BinaryExpr); ok && x.Op == token.ADD {
		return c.longer(x.X) || c.longer(x.Y)
	}
	return false
}

// literal is a function literal used as a value: what it captures goes with it
// where it goes to the heap.
func (c *viewChecker) literal(x *ast.FuncLit) labels {
	if !c.p.heapAt[c.p.at(x.Pos())] {
		return 0
	}
	ast.Inspect(x.Body, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if v := c.variable(id); v != nil && !v.IsField() && (v.Pos() < x.Pos() || v.Pos() >= x.End()) {
				c.keep(x.Pos(), c.held[v], v.Name(), "a closure in Go's heap, as "+v.Name())
			}
		}
		return true
	})
	return 0
}

// store puts l where the expression to leads.
func (c *viewChecker) store(to ast.Expr, l labels, pos token.Pos) {
	if l == 0 {
		return
	}
	place, far := "", false
	for {
		to = ast.Unparen(to)
		switch x := to.(type) {
		case *ast.Ident:
			v := c.variable(x)
			switch {
			case v == nil || x.Name == "_":
			case !far && types.IsInterface(v.Type()):
				c.keep(pos, l, v.Name(), "an interface, "+v.Name())
			case v.Parent() == c.p.pkg.Scope():
				c.keep(pos, l, v.Name(), "the package variable "+v.Name())
			case far:
				c.behind(v, l, pos, place)
			default:
				c.put(v, l)
				if c.p.movedAt[c.p.at(v.Pos())+" "+v.Name()] {
					c.keep(pos, l, v.Name(), v.Name()+", which lies in Go's heap")
				}
			}
			return
		case *ast.SelectorExpr:
			s := c.p.info.Selections[x]
			if s == nil {
				c.keep(pos, l, x.Sel.Name, "a variable of another package")
				return
			}
			if place == "" {
				place = typeName(c.typeOf(x.X)) + "." + x.Sel.Name
			}
			if s.Indirect() {
				far = true
			}
			to = x.X
		case *ast.IndexExpr:
			switch c.typeOf(x.X).Underlying().(type) {
			case *types.Map:
				if place == "" {
					place = "a map"
				}
				far = true
			case *types.Slice, *types.Pointer:
				far = true
			}
			to = x.X
		case *ast.StarExpr:
			far, to = true, x.X
		case *ast.SliceExpr:
			far, to = true, x.X
		default:
			c.keep(pos, l, place, "memory it is not known to leave ("+place+")")
			return
		}
	}
}

// behind stores l behind the pointer, map or slice v.
func (c *viewChecker) behind(v *types.Var, l labels, pos token.Pos, place string) {
	if place == "" {
		place = "memory"
	}
	if t := typeName(v.Type()); c.r.carriers[t] != "" {
		c.used[t] = true
	} else if _, ptr := v.Type().Underlying().(*types.Pointer); ptr {
		c.keep(pos, l, place, fmt.Sprintf("%s, behind %s", place, v.Name()))
		return
	}
	for i, p := range c.fn.params {
		if p == v {
			if c.fn.into[i]|l != c.fn.into[i] {
				c.fn.into[i] |= l
				c.grew = true
			}
			c.put(v, l)
			return
		}
	}
	if c.near(v) {
		c.put(v, l)
		return
	}
	c.keep(pos, l, place, fmt.Sprintf("%s, behind %s", place, v.Name()))
}

// near reports whether all v is given leads to variables on the stack: the
// address of one, or of a literal the compiler leaves there.
func (c *viewChecker) near(v *types.Var) bool {
	ok, any := true, false
	ast.Inspect(c.fn.decl.Body, func(n ast.Node) bool {
		s, is := n.(*ast.AssignStmt)
		if !is {
			return true
		}
		for i, l := range s.Lhs {
			if id, is := l.(*ast.Ident); !is || c.variable(id) != v {
				continue
			}
			any = true
			if len(s.Rhs) != len(s.Lhs) || !c.nearExpr(s.Rhs[i]) {
				ok = false
			}
		}
		return true
	})
	return ok && any
}

func (c *viewChecker) nearExpr(e ast.Expr) bool {
	switch x := ast.Unparen(e).(type) {
	case *ast.UnaryExpr:
		switch y := ast.Unparen(x.X).(type) {
		case *ast.CompositeLit:
			return !c.p.heapAt[c.p.at(x.Pos())]
		case *ast.Ident:
			v := c.variable(y)
			return x.Op == token.AND && v != nil && v.Parent() != c.p.pkg.Scope() && !c.p.movedAt[c.p.at(v.Pos())+" "+v.Name()]
		}
	case *ast.SliceExpr:
		if id, ok := ast.Unparen(x.X).(*ast.Ident); ok {
			if v := c.variable(id); v != nil {
				_, array := v.Type().Underlying().(*types.Array)
				return array && v.Parent() != c.p.pkg.Scope() && !c.p.movedAt[c.p.at(v.Pos())+" "+v.Name()]
			}
		}
	}
	return false
}

// call is what the call x may give, its arguments followed into it.
func (c *viewChecker) call(x *ast.CallExpr) labels {
	fun := ast.Unparen(x.Fun)
	if tv := c.p.info.Types[fun]; tv.IsType() {
		return c.convert(tv.Type, x.Args[0])
	}
	if ix, ok := fun.(*ast.IndexExpr); ok {
		fun = ix.X // a generic function's instance
	}
	var o types.Object
	var recv ast.Expr
	switch f := fun.(type) {
	case *ast.Ident:
		o = c.p.info.Uses[f]
	case *ast.SelectorExpr:
		if s := c.p.info.Selections[f]; s != nil {
			o, recv = s.Obj(), f.X
		} else {
			o = c.p.info.Uses[f.Sel]
		}
	case *ast.FuncLit:
		c.enter(f, x.Args)
		return c.gives[f]
	}
	args := make([]labels, len(x.Args)+1)
	if recv != nil {
		args[0] = c.of(recv)
	}
	for i, a := range x.Args {
		args[i+1] = c.of(a)
	}
	out := c.mayHold(c.typeOf(x)) || isTuple(c.typeOf(x))
	res := func(l labels) labels {
		if out {
			return l
		}
		return 0
	}
	all := func() (l labels) {
		for _, a := range args {
			l |= a
		}
		return l
	}
	switch o := o.(type) {
	case *types.Builtin:
		return res(c.builtin(o.Name(), x, args))
	case *types.Var:
		if ls := c.lits[o]; len(ls) != 0 {
			var l labels
			for _, f := range ls {
				c.enter(f, x.Args)
				l |= c.gives[f]
			}
			return res(l)
		}
		name := o.Name()
		if o.IsField() {
			name = typeName(c.typeOf(fun.(*ast.SelectorExpr).X)) + "." + name
		}
		if c.r.reads[name] != "" {
			if all() != 0 {
				c.used[name] = true
			}
			return 0
		}
		args[0] = 0
		c.keep(x.Pos(), all(), name, "a call of the function value "+name)
		return 0
	case *types.Func:
		o = o.Origin()
		name := funcName(o, c.p.pkg)
		if c.r.sources[name] {
			return res(1)
		}
		if c.r.reads[name] != "" {
			if all() != 0 {
				c.used[name] = true
			}
			return 0
		}
		sig := o.Signature()
		for i, a := range args[1:] {
			if n := sig.Params().Len(); a != 0 && n > 0 {
				t := sig.Params().At(min(i, n-1)).Type()
				if s, ok := t.(*types.Slice); ok && sig.Variadic() && i >= n-1 && !x.Ellipsis.IsValid() {
					t = s.Elem()
				}
				if _, param := t.(*types.TypeParam); !param && types.IsInterface(t) {
					c.keep(x.Pos(), a, name, "an interface, an argument of "+name)
					args[i+1] = 0
				}
			}
		}
		if fn := c.fns[o]; fn != nil {
			return res(c.known(fn, x, recv, args))
		}
		return res(c.outside(o, name, x, args))
	}
	return 0
}

func isTuple(t types.Type) bool { _, ok := t.(*types.Tuple); return ok }

// known is a call of a function of the package.
func (c *viewChecker) known(fn *viewFn, x *ast.CallExpr, recv ast.Expr, args []labels) (l labels) {
	at := func(i int) int { return min(i, len(fn.params)-1) } // a variadic's
	with := func(of labels) (l labels) {
		l = of & 1
		for i, a := range args {
			if of>>(at(i)+1)&1 != 0 {
				l |= a
			}
		}
		return l
	}
	for i, a := range args {
		if a != 0 && fn.keeps>>(at(i)+1)&1 != 0 {
			c.keep(x.Pos(), a, fn.name, fn.name+", which puts it to "+fn.why[at(i)])
		}
	}
	for k, of := range fn.into {
		in := with(of)
		if in == 0 {
			continue
		}
		var to ast.Expr
		if k == 0 {
			to = recv
		} else if k <= len(x.Args) {
			to = x.Args[k-1]
		}
		if to == nil {
			continue
		}
		if u, ok := ast.Unparen(to).(*ast.UnaryExpr); ok && u.Op == token.AND {
			c.store(u.X, in, x.Pos())
		} else if _, ptr := c.typeOf(to).Underlying().(*types.Pointer); ptr {
			c.store(&ast.StarExpr{X: to}, in, x.Pos())
		} else {
			c.store(to, in, x.Pos()) // a variable whose address the call takes
		}
	}
	return with(fn.gives)
}

// outside is a call of a function of another package, or an interface's.
func (c *viewChecker) outside(o *types.Func, name string, x *ast.CallExpr, args []labels) (l labels) {
	sig := o.Signature()
	if r := sig.Recv(); r != nil && types.IsInterface(r.Type()) {
		args[0] = 0
		for _, a := range args {
			l |= a
		}
		c.keep(x.Pos(), l, name, "a call of the interface's method "+name)
		return 0
	}
	any := false
	for _, a := range args {
		any = any || a != 0
	}
	if !any || o.Pkg() == nil {
		return 0
	}
	if o.Pkg().Path() == "unsafe" {
		return args[1]
	}
	q := c.p.fset.Position(o.Pos())
	of := c.leaksOf(o.Pkg().Path())[filepath.Base(q.Filename)+":"+fmt.Sprint(q.Line)]
	for i, a := range args {
		if a == 0 {
			continue
		}
		v := sig.Recv()
		if n := sig.Params().Len(); i > 0 && n > 0 {
			v = sig.Params().At(min(i-1, n-1))
		}
		if v == nil {
			continue
		}
		how := of[v.Name()]
		if how&1 != 0 {
			c.keep(x.Pos(), a, name, name+", which the compiler says keeps its "+v.Name())
		}
		if how&2 != 0 {
			l |= a
		}
	}
	return l
}

var leaking = regexp.MustCompile(`^((?:[A-Za-z]:)?[^:]+):(\d+):\d+: leaking param(?: content)?: (\w+)( to result .*)?$`)

// leaksOf is what the compiler says of the parameters of the package at path.
func (c *viewChecker) leaksOf(path string) map[string]leak {
	if m, ok := c.leaks[path]; ok {
		return m
	}
	m := map[string]leak{}
	c.leaks[path] = m
	lines := c.p.said[path]
	if lines == nil { // another module's, or Go's own
		// Once more where nothing is said, which the build cache may have lost
		// (compiled's again): it would read as a package that keeps no parameter.
		for _, flags := range []string{"-m", "-m " + uncached()} {
			cmd := exec.Command("go", "build", "-gcflags="+path+"="+flags, path)
			cmd.Dir = c.p.dir
			out, err := cmd.CombinedOutput()
			if err != nil {
				panic(fmt.Sprintf("go build -gcflags=-m %s: %v\n%s", path, err, out))
			}
			if lines = strings.Split(string(out), "\n"); len(lines) > 1 {
				break
			}
		}
	}
	for _, l := range lines {
		if s := leaking.FindStringSubmatch(l); s != nil {
			at := s[1][strings.LastIndexAny(s[1], `/\`)+1:] + ":" + s[2]
			if m[at] == nil {
				m[at] = leak{}
			}
			if s[4] != "" {
				m[at][s[3]] |= 2
			} else {
				m[at][s[3]] |= 1
			}
		}
	}
	return m
}

// convert is a conversion of a to t: between text and bytes it copies.
func (c *viewChecker) convert(t types.Type, a ast.Expr) labels {
	l := c.of(a)
	_, from := c.typeOf(a).Underlying().(*types.Slice)
	_, to := t.Underlying().(*types.Slice)
	if from != to || !c.mayHold(t) {
		return 0
	}
	return l
}

func (c *viewChecker) builtin(name string, x *ast.CallExpr, args []labels) (l labels) {
	switch name {
	case "append":
		s, _ := c.typeOf(x).Underlying().(*types.Slice)
		if s != nil && c.mayHold(s.Elem()) {
			for _, a := range args[2:] {
				l |= a
			}
			c.keep(x.Pos(), l, "append", "the elements of a slice")
		}
		return args[1] | l
	case "copy":
		if s, _ := c.typeOf(x.Args[0]).Underlying().(*types.Slice); s != nil && c.mayHold(s.Elem()) {
			c.store(&ast.StarExpr{X: x.Args[0]}, args[2], x.Pos())
		}
	case "String", "StringData", "Slice", "SliceData", "Add":
		return args[1]
	case "min", "max":
		for _, a := range args {
			l |= a
		}
		return l
	case "panic":
		c.keep(x.Pos(), args[1], "panic", "a panic")
	}
	return 0
}

// enter gives the arguments to a literal's parameters.
func (c *viewChecker) enter(f *ast.FuncLit, args []ast.Expr) {
	i := 0
	for _, l := range f.Type.Params.List {
		for _, n := range l.Names {
			if i < len(args) {
				if v, ok := c.p.info.Defs[n].(*types.Var); ok {
					c.put(v, c.of(args[i]))
				}
			}
			i++
		}
	}
}

// walk looks at each statement and expression of n.
func (c *viewChecker) walk(n ast.Node) {
	ast.Inspect(n, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			c.literal(x)
			was := c.in
			c.in = x
			c.walk(x.Body)
			c.in = was
			return false
		case *ast.AssignStmt:
			c.assign(x.Lhs, x.Rhs, x.Pos())
		case *ast.ValueSpec:
			if len(x.Values) != 0 {
				var l []ast.Expr
				for _, n := range x.Names {
					l = append(l, n)
				}
				c.assign(l, x.Values, x.Pos())
			}
		case *ast.RangeStmt:
			if _, text := c.typeOf(x.X).Underlying().(*types.Basic); !text {
				for _, e := range []ast.Expr{x.Key, x.Value} {
					if e != nil && c.mayHold(c.typeOf(e)) {
						c.store(e, c.of(x.X), x.Pos())
					}
				}
			}
		case *ast.TypeSwitchStmt:
			var e ast.Expr
			switch s := x.Assign.(type) {
			case *ast.AssignStmt:
				e = s.Rhs[0]
			case *ast.ExprStmt:
				e = s.X
			}
			if a, ok := ast.Unparen(e).(*ast.TypeAssertExpr); ok {
				for _, cl := range x.Body.List {
					if v, ok := c.p.info.Implicits[cl].(*types.Var); ok {
						c.put(v, c.of(a.X))
					}
				}
			}
		case *ast.ReturnStmt:
			for _, e := range x.Results {
				c.give(c.of(e))
			}
		case *ast.SendStmt:
			c.keep(x.Pos(), c.of(x.Value), "channel", "a channel")
		case *ast.GoStmt:
			for _, a := range x.Call.Args {
				c.keep(x.Pos(), c.of(a), "go", "another goroutine")
			}
		case *ast.CallExpr:
			c.call(x)
		case *ast.CompositeLit:
			c.of(x)
		}
		return true
	})
}

func (c *viewChecker) assign(lhs, rhs []ast.Expr, pos token.Pos) {
	for _, e := range lhs {
		if x, ok := ast.Unparen(e).(*ast.IndexExpr); ok {
			if _, m := c.typeOf(x.X).Underlying().(*types.Map); m {
				c.keep(pos, c.of(x.Index), "a map", "a map's key")
			}
		}
	}
	if len(rhs) == 1 && len(lhs) > 1 {
		l := c.of(rhs[0])
		for _, e := range lhs {
			if id, ok := e.(*ast.Ident); ok && id.Name == "_" || !c.mayHold(c.typeOf(e)) {
				continue
			}
			c.store(e, l, pos)
		}
		return
	}
	for i, e := range rhs {
		if f, ok := ast.Unparen(e).(*ast.FuncLit); ok {
			if id, ok := lhs[i].(*ast.Ident); ok {
				if v := c.variable(id); v != nil && !contains(c.lits[v], f) {
					c.lits[v] = append(c.lits[v], f)
					c.grew = true
				}
			}
			continue
		}
		c.store(lhs[i], c.of(e), pos)
	}
}

func contains(l []*ast.FuncLit, f *ast.FuncLit) bool {
	for _, x := range l {
		if x == f {
			return true
		}
	}
	return false
}
