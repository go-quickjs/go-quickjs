package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"sort"
	"strings"
)

// The rule of layouts kept (docs/engine-heap-design.md, "Shapes and atoms"): a layout is kept
// for other objects only if objects share it. One that is a single object's own changes
// in place with it, and another object given it would have its names. Whoever keeps a
// layout, or its number, for objects made later asks sharedLayout first.
//
// The rule finds
//   - each write of a layout, or of a layout's number, into a field or a variable of the
//     package, but where what is written has come from the one that asks, or the field
//     is known to be compared only, or to hold what is shared by how it is made
//     (layoutRules.fields, each with the reason);
//   - each making of many objects by one layout: a call of a maker in a loop whose
//     layout was had before the loop, and a batch of the heap's.
//
// It does not see what native code writes, nor which layout a field known holds: a heap
// that checks itself does, by the objects (heap.OwnLayout), and by the fields known to
// have shared ones alone (package vm's askShared, TestSharedLayoutsAreLookedAt).

type layoutRules struct {
	// shape is the layouts' type; numbers are the functions, and the fields, that give
	// a layout's number.
	shape   string
	numbers map[string]bool
	// asks are the functions whose result objects share, and passes those that give
	// back what they are given.
	asks, passes map[string]bool
	// makers are the functions that make an object by a layout or a number of one, or
	// give an object one, by the place of the argument, and batches those that make many.
	makers, batches map[string]int
	// fields are those known, by type and name, and why: one that begins with "shared"
	// has only layouts that objects share.
	fields map[string]string
}

type layoutFinding struct {
	pos      token.Pos
	fn, what string
}

func (f layoutFinding) String(p *pkgInfo) string {
	return fmt.Sprintf("%s: %s: %s", p.at(f.pos), f.fn, f.what)
}

// checkLayouts finds in p what r forbids, and says which of r's fields and asking
// functions it met.
func checkLayouts(p *pkgInfo, r layoutRules) (found []layoutFinding, used map[string]bool) {
	used = map[string]bool{}
	for _, f := range p.files {
		if p.pkgOf(f) != p.pkg {
			continue
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			l := layoutsOf{p: p, r: r, defs: map[types.Object][]ast.Expr{}, at: map[types.Object][]token.Pos{}}
			l.gather(fd)
			name := funcName(p.info.Defs[fd.Name].(*types.Func), p.pkg)
			for _, w := range l.writes {
				field := l.fieldName(w.to)
				if field == "" || !l.isLayout(w.e, nil) {
					continue
				}
				if r.fields[field] != "" {
					used[field] = true
					continue
				}
				if !l.asked(w.e, nil) {
					found = append(found, layoutFinding{w.to.Pos(), name, "keeps a layout in " + field + " and has not asked whether objects share it"})
				}
			}
			l.many(fd.Body, nil, func(at ast.Expr, pos token.Pos, what string) {
				if !l.asked(at, nil) {
					found = append(found, layoutFinding{pos, name, what})
				}
			})
			for a := range l.met {
				used[a] = true
			}
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].pos < found[j].pos })
	return found, used
}

// layoutsOf is what the rule knows of a function: what each of its variables is given.
type layoutsOf struct {
	p      *pkgInfo
	r      layoutRules
	defs   map[types.Object][]ast.Expr
	at     map[types.Object][]token.Pos
	writes []layoutWrite
	params map[types.Object]bool // what a caller gives, of which nothing is known
	met    map[string]bool
}

type layoutWrite struct{ to, e ast.Expr }

func (l *layoutsOf) gather(fd *ast.FuncDecl) {
	l.met, l.params = map[string]bool{}, map[types.Object]bool{}
	ast.Inspect(fd, func(n ast.Node) bool {
		if t, ok := n.(*ast.FuncType); ok {
			for _, f := range t.Params.List {
				for _, id := range f.Names {
					l.params[l.p.info.ObjectOf(id)] = true
				}
			}
		}
		return true
	})
	give := func(to, e ast.Expr) {
		if id, ok := ast.Unparen(to).(*ast.Ident); ok {
			if o := l.p.info.ObjectOf(id); o != nil && o.Parent() != l.p.pkg.Scope() {
				l.defs[o] = append(l.defs[o], e)
				l.at[o] = append(l.at[o], to.Pos())
				return
			}
		}
		l.writes = append(l.writes, layoutWrite{to, e})
	}
	ast.Inspect(fd, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, to := range n.Lhs {
				if len(n.Rhs) == len(n.Lhs) {
					give(to, n.Rhs[i])
				} else if l.isShape(to) {
					give(to, n.Rhs[0])
				}
			}
		case *ast.ValueSpec:
			for i, id := range n.Names {
				if len(n.Values) == len(n.Names) {
					give(id, n.Values[i])
				} else if len(n.Values) == 1 && l.isShape(id) {
					give(id, n.Values[0])
				}
			}
		case *ast.RangeStmt:
			for _, to := range []ast.Expr{n.Key, n.Value} {
				if to != nil {
					give(to, n.X)
				}
			}
		case *ast.CompositeLit:
			t := l.p.info.TypeOf(n)
			if t == nil {
				break
			}
			if ptr, ok := t.Underlying().(*types.Pointer); ok {
				t = ptr.Elem()
			}
			s, ok := t.Underlying().(*types.Struct)
			if !ok {
				break
			}
			for i, e := range n.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					if l.p.typeName(t) == "" {
						continue
					}
					l.writes = append(l.writes, layoutWrite{fieldOf{kv.Key.(*ast.Ident), l.p.typeName(t)}.expr(), kv.Value})
				} else if i < s.NumFields() && l.p.typeName(t) != "" {
					l.writes = append(l.writes, layoutWrite{fieldOf{&ast.Ident{NamePos: e.Pos(), Name: s.Field(i).Name()}, l.p.typeName(t)}.expr(), e})
				}
			}
		}
		return true
	})
}

// fieldOf stands for the field of a structure made with its fields named, as the
// expression that fieldName knows.
type fieldOf struct {
	id  *ast.Ident
	typ string
}

func (f fieldOf) expr() ast.Expr {
	return &ast.SelectorExpr{X: &ast.BadExpr{From: f.id.Pos(), To: f.id.Pos()}, Sel: &ast.Ident{NamePos: f.id.Pos(), Name: f.typ + "." + f.id.Name}}
}

// fieldName is the field or the package's variable that e, written to, is or lies in.
func (l *layoutsOf) fieldName(e ast.Expr) string {
	for {
		switch x := ast.Unparen(e).(type) {
		case *ast.IndexExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.SelectorExpr:
			if _, ok := x.X.(*ast.BadExpr); ok {
				return x.Sel.Name
			}
			if s := l.p.info.Selections[x]; s != nil {
				// The structure the field is declared in, past those it is embedded in.
				t := s.Recv()
				for _, i := range s.Index()[:len(s.Index())-1] {
					if ptr, ok := t.Underlying().(*types.Pointer); ok {
						t = ptr.Elem()
					}
					t = t.Underlying().(*types.Struct).Field(i).Type()
				}
				if t := l.p.typeName(t); t != "" {
					return t + "." + x.Sel.Name
				}
				return "" // a type of the function's own
			}
			return x.Sel.Name
		case *ast.Ident:
			if o := l.p.info.ObjectOf(x); o != nil && o.Parent() == l.p.pkg.Scope() {
				return x.Name
			}
			// A variable that names a field's array or pointer.
			if ds := l.defs[l.p.info.ObjectOf(x)]; len(ds) == 1 {
				if u, ok := ast.Unparen(ds[0]).(*ast.UnaryExpr); ok && u.Op == token.AND {
					e = u.X
					continue
				}
			}
			return ""
		default:
			return ""
		}
	}
}

func (l *layoutsOf) callee(c *ast.CallExpr) string {
	f := ast.Unparen(c.Fun)
	if x, ok := f.(*ast.IndexExpr); ok {
		f = ast.Unparen(x.X)
	}
	switch x := f.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return x.Sel.Name
	}
	return ""
}

func (l *layoutsOf) isShape(e ast.Expr) bool {
	t := l.p.info.TypeOf(e)
	if t == nil {
		return false
	}
	if tu, ok := t.(*types.Tuple); ok {
		for i := range tu.Len() {
			if l.p.typeName(tu.At(i).Type()) == l.r.shape {
				return true
			}
		}
		return false
	}
	_, ptr := types.Unalias(t).(*types.Pointer)
	return ptr && l.p.typeName(t) == l.r.shape
}

// isLayout reports whether e is a layout or the number of one.
func (l *layoutsOf) isLayout(e ast.Expr, seen map[types.Object]bool) bool {
	e = ast.Unparen(e)
	if t := l.p.info.TypeOf(e); t != nil {
		if b, ok := t.Underlying().(*types.Basic); ok && b.Info()&types.IsInteger == 0 && b.Kind() != types.UnsafePointer {
			return false
		}
	}
	if l.isShape(e) {
		return !l.p.info.Types[e].IsNil()
	}
	switch x := e.(type) {
	case *ast.CallExpr:
		if len(x.Args) == 1 && l.p.info.Types[x.Fun].IsType() {
			return l.isLayout(x.Args[0], seen)
		}
		return l.r.numbers[l.callee(x)]
	case *ast.SelectorExpr:
		return l.r.numbers[x.Sel.Name] && l.isShape(x.X)
	case *ast.Ident:
		o := l.p.info.ObjectOf(x)
		if seen[o] {
			return false
		}
		for _, d := range l.defs[o] {
			if l.isLayout(d, with(seen, o)) {
				return true
			}
		}
	}
	return false
}

func with(seen map[types.Object]bool, o types.Object) map[types.Object]bool {
	m := map[types.Object]bool{o: true}
	for k := range seen {
		m[k] = true
	}
	return m
}

// asked reports whether e is a layout that objects share, or the number of one: what
// one of asks gives, by itself or by way of passes, a field that is not known otherwise,
// whose writes are held to the same, none, or a variable given nothing else.
func (l *layoutsOf) asked(e ast.Expr, seen map[types.Object]bool) bool {
	e = ast.Unparen(e)
	if tv := l.p.info.Types[e]; tv.IsNil() || tv.Value != nil {
		return true
	}
	switch x := e.(type) {
	case *ast.CallExpr:
		if len(x.Args) == 1 && l.p.info.Types[x.Fun].IsType() {
			return l.asked(x.Args[0], seen)
		}
		n := l.callee(x)
		if l.r.asks[n] {
			l.met[n] = true
			return true
		}
		if l.r.passes[n] || l.r.numbers[n] {
			return len(x.Args) != 0 && l.asked(x.Args[len(x.Args)-1], seen)
		}
	case *ast.SelectorExpr:
		if l.r.numbers[x.Sel.Name] {
			return l.asked(x.X, seen)
		}
		n := l.fieldName(x)
		if strings.HasPrefix(l.r.fields[n], "shared") {
			l.met[n] = true
			return true
		}
		return n != "" && l.r.fields[n] == ""
	case *ast.IndexExpr:
		return l.asked(x.X, seen)
	case *ast.Ident:
		o := l.p.info.ObjectOf(x)
		if seen[o] {
			return true
		}
		ds := l.defs[o]
		// One that asks as it is given, or is asked again in its own place, counts from
		// there: s = sharedLayout(s).
		for _, d := range ds {
			if c, ok := ast.Unparen(d).(*ast.CallExpr); ok && l.r.asks[l.callee(c)] {
				l.met[l.callee(c)] = true
				return true
			}
		}
		for _, d := range ds {
			if !l.asked(d, with(seen, o)) {
				return false
			}
		}
		return len(ds) != 0 && !l.params[o]
	}
	return false
}

// many finds in n each making of many objects by one layout: loop is the innermost loop
// around, or nil.
func (l *layoutsOf) many(n ast.Node, loop ast.Node, report func(at ast.Expr, pos token.Pos, what string)) {
	ast.Inspect(n, func(m ast.Node) bool {
		if m == n {
			return true
		}
		switch m := m.(type) {
		case *ast.ForStmt:
			l.many(m, m, report)
			return false
		case *ast.RangeStmt:
			l.many(m, m, report)
			return false
		case *ast.CallExpr:
			name := l.callee(m)
			if i, ok := l.r.batches[name]; ok && i < len(m.Args) && l.isLayout(m.Args[i], nil) {
				report(m.Args[i], m.Pos(), "makes objects by "+name+" of one layout and has not asked whether objects share it")
			}
			if i, ok := l.r.makers[name]; ok && loop != nil && i < len(m.Args) && l.isLayout(m.Args[i], nil) {
				for _, e := range l.before(m.Args[i], loop, nil) {
					report(e, m.Pos(), "gives a layout had before the loop to each object by "+name+" and has not asked whether objects share it")
				}
			}
		}
		return true
	})
}

// before is, of a layout e that objects made in loop are given, what was had before
// the loop: e itself, a variable that nothing in loop gives anything, or a field; or
// what a variable of the loop is given of those.
func (l *layoutsOf) before(e ast.Expr, loop ast.Node, seen map[types.Object]bool) (had []ast.Expr) {
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		o, within := l.p.info.ObjectOf(x), false
		if seen[o] {
			return nil
		}
		for i, at := range l.at[o] {
			if loop.Pos() <= at && at < loop.End() {
				within = true
				if d := l.defs[o][i]; l.isLayout(d, nil) {
					had = append(had, l.before(d, loop, with(seen, o))...)
				}
			}
		}
		if within {
			return had
		}
		return []ast.Expr{x}
	case *ast.SelectorExpr:
		if len(l.before(x.X, loop, seen)) != 0 {
			return []ast.Expr{x}
		}
	case *ast.CallExpr:
		if (l.r.passes[l.callee(x)] || l.r.numbers[l.callee(x)]) && len(x.Args) != 0 {
			return l.before(x.Args[len(x.Args)-1], loop, seen)
		}
	}
	return nil
}

func vmLayoutRules() layoutRules {
	return layoutRules{
		shape:   "shape",
		numbers: set("recordID", "layoutNumber", "layoutNumbered", "ensureShapeRecord"),
		asks:    set("sharedLayout", "layoutShapeOf", "jitRegExpEnsureMatchLayout"),
		passes:  set("markProgram", "remember", "rememberObj"),
		makers: map[string]int{"newShapedLiteral": 0, "newShapedRecord": 0, "newRoomyObject": 0, "newRoomyRecord": 0, "newLiteralPair": 0,
			"objSetShape": 1, "genAllocShaped": 3, "newShapedWith": 0, "AllocObjectWithFlags": 0, "AllocObject": 0, "AllocArrayWithFlags": 0,
			"AllocArrayOf": 0, "AllocExotic": 1, "AllocWithExtern": 1, "AllocFunctionWithExtern": 0, "AllocFunction": 0, "AllocFunctionWithFlags": 0, "AllocClosure": 0},
		batches: map[string]int{"AllocObjectBatch": 0, "AllocArrayBatch": 0, "AllocSharedArrayBatch": 0},
		fields: map[string]string{
			"PropertyCase.Shape":          "compared with an object's by the code compiled",
			"ResultLayout.Shape":          "compared with a result's by the code compiled",
			"jitPropCellAdd.from":         "compared with an object's",
			"jitHeldEntry.shape":          "what a cache's entry has, for a compile to compare",
			"jitHeldEntry.s1":             "what a cache's entry has, for a compile to compare",
			"jitHeldEntry.s2":             "what a cache's entry has, for a compile to compare",
			"Context.StringShape":         "compared with String.prototype's",
			"siteHeld.root":               "what a site had before, compared with what it has",
			"siteHeld.from":               "what a site had before, compared with what it has",
			"memoryMeter.dictShape":       "what was measured last",
			"ctorFast.s2":                 "compared with a prototype's",
			"propCache.ownShapeID":        "the number of ownShape",
			"sharedEntry.shape":           "compared with an object's",
			"sharedEntry.s1":              "compared with a prototype's",
			"sharedEntry.s2":              "compared with a prototype's",
			"ArgumentsSite.Objects":       "compared with the object's by the code compiled",
			"ArgumentsSite.Shapes":        "compared with an arguments object's by the code compiled",
			"GlobalSite.ScopeShape":       "compared with the scope's by the code compiled",
			"Header.Aux32":                "an object's own, given at once: one that is given to more is found by where it was kept",
			"Holder.Shape":                "compared with a holder's by the code compiled",
			"MegaEntry.Next":              "shared: a transition's end, asked of there (unique)",
			"MegaEntry.Shape":             "compared with a holder's",
			"PropertyAdd.From":            "compared with an object's by the code compiled",
			"PropertyAdd.Next":            "shared: a transition's end, which who asks for it has asked of (unique)",
			"PropertySite.Shape":          "compared with a holder's by the code compiled",
			"Realm.regexpProtoShape":      "compared with RegExp.prototype's",
			"Runtime.shapeTable":          "the table that gives a layout for its number",
			"conversion.shape":            "compared with an object's",
			"ctorFast.fnProtoShape":       "compared with Function.prototype's",
			"ctorFast.initFnShape":        "compared with an initializer's",
			"ctorFast.root":               "shared: the constructor's ctorRoot",
			"ctorFast.s1":                 "compared with a prototype's",
			"deepAdd.from":                "compared with an object's",
			"deepAdd.next":                "shared: a transition's end, asked of there (unique)",
			"deepAdd.shapes":              "compared with the prototypes'",
			"dictKeys.shape":              "compared with the object's whose keys were asked for",
			"forInState.shapeID":          "compared with the object's that the loop walks",
			"funcData.ctorRoot":           "shared: made for the constructor's objects (ctorRoot)",
			"groupsLayout.shape":          "shared: a copy that is no object's",
			"hasEntry.shape":              "compared with an object's",
			"instanceOfEntry.shape":       "compared with a constructor's",
			"item.s":                      "the walk that prints the tree",
			"jitAccessorCase.shape":       "compared with an object's",
			"jitAccessorCase.shapes":      "compared with the prototypes'",
			"jitCallConstruct.protoShape": "compared with a constructor's",
			"jitCallProtos.apShape":       "compared with Array.prototype's",
			"jitCallProtos.opShape":       "compared with Object.prototype's",
			"jitCmpOperand.none":          "compared with an object's",
			"jitCopyEntry.from":           "compared with the object's that is copied into",
			"jitCopyEntry.src":            "compared with the object's that is copied",
			"jitCopyEntry.to":             "shared: a transition's end, asked of there (unique)",
			"jitDeepAdd.from":             "compared with an object's",
			"jitDeepAdd.next":             "shared: a transition's end, asked of there (unique)",
			"jitDeepAdd.shapes":           "compared with the prototypes'",
			"jitDeepRead.shape":           "compared with an object's",
			"jitDeepSeen.from":            "compared with an object's",
			"jitDeepSeen.next":            "shared: a transition's end, which fillStoreCache asks of (unique)",
			"jitLiteral.root":             "shared: the site's root (siteRoot)",
			"jitMissed.shape":             "compared with an object's",
			"jitPoolSource.root":          "shared: the site's root (siteRoot)",
			"jitRegExpRealm.protoShape":   "compared with RegExp.prototype's",
			"jitRegExpRealm.protoShapeID": "compared with RegExp.prototype's",
			"jitRegWrite.before":          "compared with what the object has after the write",
			"jitShared.strShape":          "compared with String.prototype's",
			"jitSnapRoot.protoNow":        "compared, by a compile, with what the prototype has since",
			"jitStepResult.shape":         "compared with a prototype's",
			"jsonParser.hints":            "shared: grown from root by transitions",
			"jsonParser.root":             "shared: asked of as the parser begins (unique)",
			"looseShapeRecord.shape":      "the record of the layout itself",
			"megaEntry.shape":             "compared with an object's",
			"memoryMeter.layout":          "what was measured last",
			"nativeCtx.dictShape":         "a mark, no layout",
			"nativeCtx.setterNext":        "a mark, no layout",
			"pendingRoot.root":            "shared: a literal's root, made there",
			"primEntry.shape":             "compared with a prototype's",
			"programSites.roots":          "shared: roots that rootOfKeys makes, or a program's own",
			"propCache.next":              "shared: a transition's end, or a literal's objects', which each filling asks of (unique)",
			"propCache.ownShape":          "compared with an object's: shape where the property is its own",
			"propCache.s1":                "compared with a prototype's, but in a literal's site, whose root it is again",
			"propCache.s2":                "compared with a prototype's",
			"propCache.shape":             "compared with an object's, but in a literal's site, whose root siteRoot and rootOfKeys make: shared",
			"propCache.shapeID":           "the number of shape",
			"regCallCache.protoShape":     "compared with a constructor's",
			"restLayout.to":               "shared: grown from a root by transitions",
			"shape.more":                  "a transition's end, asked for by its edge",
			"shape.next":                  "a transition's end, asked for by its edge",
			"shape.parent":                "a layout's own tree, or a prototype's first root, which objects are given by rootFor, one each",
			"shapeEdgeKey.from":           "a key of the tree's table of transitions",
			"shapeSide.rec":               "a transition's end, asked for by its edge",
			"shapeSide.roots":             "a prototype's other roots, which objects are given by rootFor, one each",
			"shapeTree.extending":         "what the tree extends while it is swept",
			"shapeTree.poly":              "shared: made there for the objects that have their prototype in their table",
			"shapeTree.roots":             "shared: made there for a class",
			"spreadLayouts.from":          "compared with the root a spread begins at",
			"spreadLayouts.to":            "shared: grown from a root by transitions",
		},
	}
}
