package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"sort"
	"strings"
)

// shareRules name what the functions of a template share of what they have on
// Go's heap, and what makes a function's own.
type shareRules struct {
	// data are the shared structures' types: a write into one goes to all the
	// functions that share it. ids are those whose address told a function
	// from another when each had one: now it says the template at most.
	data, ids map[string]bool
	// setters are data's methods that write it, for their callers.
	setters map[string]bool
	// owns are the functions that give data that is one function's own, or is
	// not anyone's yet.
	owns map[string]bool
	// writes and compares are the functions that may write what is shared, or
	// compare the addresses, and why. Such an entry is silent about whatever
	// is added to its function later: a comparison, or a map's key, that is in
	// order says so by a remark of its own ("// sharecheck: reason", shareNotes).
	writes, compares map[string]string
	// builds are the functions that build a realm, by the start of their
	// name: the data they write is a built-in's, which has its own.
	builds string
}

func vmShareRules() shareRules {
	return shareRules{
		builds:  "Runtime.init",
		data:    set("funcData", "funcExtra", "sharedFunc"),
		ids:     set("funcData", "closure", "sharedFunc"),
		setters: set("setCtorShape", "setHomeObject", "setSuperCtor", "setFieldInit", "classPart", "setNewTarget"),
		owns:    set("Runtime.ownFn", "Runtime.newGoFuncObject", "Runtime.newNativeFn"),
		writes: map[string]string{
			"init":                      "a built-in's data is its own",
			"replaceDeadOf":             "a built-in's data is its own",
			"regexpLeaves":              "a built-in's data is its own",
			"Runtime.copyNameAndLength": "a built-in's data is its own",
			"Runtime.evalLinked":        "an eval's function is made with data of its own (newEvalCallee)",
			"funcData.begin":            "data being made",
			"regPlan":                   "the code a call enters at once is the template's",
			"planCall":                  "as regPlan's",
			"Runtime.saysOpen":          "a built-in's data is its own, and it panics at any other function",
			"Runtime.nameValue":         "the string of the template's name, for all of them",
		},
		compares: map[string]string{
			"Runtime.regCtorNote":         "a cache's entry, whose function is compared first",
			"Runtime.sharedFault":         "the check of what is shared",
			"Runtime.regTypedOf":          "typed code: a closure of one function's own",
			"Runtime.runsClosure":         "whose code a frame runs: which function it is, the frame's callee says",
			"Runtime.isCalleeOf":          "as runsClosure's: its callers compare the function too",
			"jitVerifyFrameArgs":          "whose code a frame runs",
			"Runtime.jitRegKnownCallee":   "whether Go just entered code of the template",
			"Runtime.jitRegTargetFree":    "whether the data is of the code asked of",
			"jitCallCtx.callSite":         "a construction's closure, found by its function",
			"jitCallCtx.superSite":        "a parent's closure, found by its function, or by its code where any of it will do",
			"jitCallCopy.construct":       "what the gather asked with the same closure, of a construction known by its code",
			"jitCallCopy.superTarget":     "what the gather asked with the same closure, its function compared first",
			"Runtime.jitRegPlainReceiver": "whose code a frame runs, of a function the caller knows",
			"jitState.jitEntryFrom":       "a count of entries by code",
			"jitGenLevel":                 "whose code a generator runs, found by its level",
			"Runtime.jitRegRunEnd":        "whether a frame runs other code: the captures it opened are its callee's either way",
			"Runtime.jitRegRunGo":         "whether a frame was given to other code: a sibling's is the same",
			"jitSnapshot.closureCopy":     "a copy of what the template has",
			"jitTargetsGather":            "a construction's closure, found by its function",
			"jitTargetsData.regAtOf":      "a template's register code",
			"jitTargetsData.regFor":       "a template's register code",
			"jitWalkData.lookup":          "a template's node",
			"Runtime.jitRegForwardWaits":  "whether a frame runs the template's code",
			"Runtime.jitRegEnter":         "whether the call that Go was asked for is of the code",
			"jitTypedCallee":              "typed code: a closure of one function's own",
			"jitTypedCross":               "typed code: a closure of one function's own",
			"jitTypedTwinOf":              "typed code: a closure of one function's own",
			"jitTemplateIn":               "typed code: a closure of one function's own",
			"jitWeakClosure.is":           "of the template's; a call's target is compared by its function (jitWeakObj)",
		},
	}
}

// A shareFinding is a write into what functions share, or a comparison, or a
// map, that takes two functions of a template for one.
type shareFinding struct {
	pos      token.Pos
	fn, what string
}

func (f shareFinding) String(p *pkgInfo) string {
	return fmt.Sprintf("%s: %s: %s", p.at(f.pos), f.fn, f.what)
}

// checkShares finds, in p, each write into data that is not of a function's
// own, each comparison of two of its addresses -- by == or a switch, alone or
// in a structure, or by one of package slices' functions that compare elements
// -- and each map whose keys have one, but for those with a remark that says
// why it is in order, and says which of r's exceptions it needed. A remark with
// no reason, or beside nothing it is needed for, is a finding too.
func checkShares(p *pkgInfo, r shareRules) (found []shareFinding, used map[string]bool) {
	used = map[string]bool{}
	notes := shareNotes(p)
	named := func(t types.Type, of map[string]bool) string {
		if ptr, ok := t.(*types.Pointer); ok {
			t = ptr.Elem()
		}
		if n, ok := t.(*types.Named); ok && n.Obj().Pkg() == p.pkg && of[n.Obj().Name()] {
			return n.Obj().Name()
		}
		return ""
	}
	pointer := func(e ast.Expr) string {
		t := p.info.Types[e].Type
		if _, ok := t.(*types.Pointer); !ok {
			return ""
		}
		return named(t, r.ids)
	}
	// holds is the name of the address a value of type t is or has in itself,
	// which comparing two such values compares.
	var holds func(t types.Type) string
	holds = func(t types.Type) string {
		if _, ok := t.(*types.Pointer); ok {
			return named(t, r.ids)
		}
		switch u := t.Underlying().(type) {
		case *types.Struct:
			for i := range u.NumFields() {
				if h := holds(u.Field(i).Type()); h != "" {
					return h
				}
			}
		case *types.Array:
			return holds(u.Elem())
		}
		return ""
	}
	// key reports the variable or field id, called name, if it is a map with
	// such keys.
	key := func(id *ast.Ident, name string) {
		v, ok := p.info.Defs[id].(*types.Var)
		if !ok {
			return
		}
		m, ok := v.Type().Underlying().(*types.Map)
		if !ok {
			return
		}
		if t := holds(m.Key()); t != "" && !notes.take(id.Pos(), p) {
			found = append(found, shareFinding{id.Pos(), name, "is a map by " + t + " pointers, which are one for all the functions of a template"})
		}
	}
	for _, f := range p.files {
		for _, d := range f.Decls {
			if gd, ok := d.(*ast.GenDecl); ok {
				for _, s := range gd.Specs {
					switch s := s.(type) {
					case *ast.ValueSpec:
						for _, id := range s.Names {
							key(id, id.Name)
						}
					case *ast.TypeSpec:
						ast.Inspect(s.Type, func(n ast.Node) bool {
							if f, ok := n.(*ast.Field); ok {
								for _, id := range f.Names {
									key(id, s.Name.Name+"."+id.Name)
								}
							}
							return true
						})
					}
				}
			}
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			name := fd.Name.Name
			if fd.Recv != nil {
				t := p.info.Types[fd.Recv.List[0].Type].Type
				if ptr, ok := t.(*types.Pointer); ok {
					t = ptr.Elem()
				}
				if n, ok := t.(*types.Named); ok {
					if r.data[n.Obj().Name()] && r.setters[name] {
						continue // its callers'
					}
					name = n.Obj().Name() + "." + name
				}
			}
			report := func(pos token.Pos, except map[string]string, what string) {
				if r.builds != "" && strings.HasPrefix(name, r.builds) {
					return
				}
				if _, ok := except[name]; ok {
					used[name] = true
					return
				}
				found = append(found, shareFinding{pos, name, what})
			}
			compared := func(pos token.Pos, what string) {
				if !notes.take(pos, p) {
					report(pos, r.compares, what)
				}
			}
			own := ownVars(p, r, fd)
			write := func(e ast.Expr) {
				// The innermost structure of data that e lies in, and what
				// names it.
				for x := ast.Unparen(e); ; {
					switch y := x.(type) {
					case *ast.IndexExpr:
						if _, ok := p.info.Types[y.X].Type.Underlying().(*types.Array); !ok {
							return // what a slice or a map names is not in it
						}
						x = ast.Unparen(y.X)
						continue
					case *ast.StarExpr:
						if t := named(p.info.Types[y.X].Type, r.data); t != "" {
							if !own.is(y.X) {
								report(e.Pos(), r.writes, "writes a "+t+" that functions may share")
							}
						}
						return
					case *ast.SelectorExpr:
						if t := named(p.info.Types[y.X].Type, r.data); t != "" {
							if !own.is(y.X) {
								report(e.Pos(), r.writes, "writes "+t+"."+y.Sel.Name+", which functions may share")
							}
							return
						}
						// Nor what a pointer names; a package's variable is no
						// structure's part.
						if t := p.info.Types[y.X].Type; t == nil {
							return
						} else if _, ok := t.Underlying().(*types.Pointer); ok {
							return
						}
						x = ast.Unparen(y.X)
						continue
					}
					return
				}
			}
			ast.Inspect(fd, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.Ident:
					key(n, name)
				case *ast.AssignStmt:
					if n.Tok != token.DEFINE {
						for _, l := range n.Lhs {
							write(l)
						}
					}
				case *ast.IncDecStmt:
					write(n.X)
				case *ast.CallExpr:
					if s, ok := ast.Unparen(n.Fun).(*ast.SelectorExpr); ok && r.setters[s.Sel.Name] {
						if t := named(p.info.Types[s.X].Type, r.data); t != "" && !own.is(s.X) {
							report(n.Pos(), r.writes, "calls "+t+"."+s.Sel.Name+" of data that functions may share")
						}
					}
					if fn, t := comparesElements(p, n); t != nil {
						if t := holds(t); t != "" {
							compared(n.Pos(), "compares "+t+" pointers by slices."+fn+", which are one for all the functions of a template")
						}
					}
				case *ast.BinaryExpr:
					if n.Op == token.EQL || n.Op == token.NEQ {
						if a, b := pointer(n.X), pointer(n.Y); a != "" && a == b {
							compared(n.OpPos, "compares two "+a+" pointers, which are one for all the functions of a template")
						} else if t := p.info.Types[n.X].Type; t != nil && a == "" && b == "" && !empty(n.X) && !empty(n.Y) {
							if a := holds(t); a != "" {
								compared(n.OpPos, "compares two structures by their "+a+" pointers, which are one for all the functions of a template")
							}
						}
					}
				case *ast.SwitchStmt:
					if n.Tag == nil {
						break
					}
					if t := holds(p.info.Types[n.Tag].Type); t != "" {
						for _, c := range n.Body.List {
							for _, e := range c.(*ast.CaseClause).List {
								if !p.info.Types[e].IsNil() {
									compared(e.Pos(), "compares two "+t+" pointers, which are one for all the functions of a template")
								}
							}
						}
					}
				}
				return true
			})
		}
	}
	for _, n := range notes {
		if !n.used {
			found = append(found, shareFinding{n.pos, "a remark", "is beside no comparison and no map that needs one, or beside a second"})
		} else if len(n.why) < 8 {
			found = append(found, shareFinding{n.pos, "a remark", "has no reason"})
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].pos < found[j].pos })
	return found, used
}

// A shareNote is a remark, "// sharecheck: reason", on the line of a comparison or
// a map or right above it: why that one takes no two functions of a template
// for one that differ in what it is asked for.
type shareNote struct {
	pos  token.Pos
	at   string // the line it ends on
	next string // the one after
	why  string
	used bool
}

type shareNoteList []*shareNote

// shareNotes are the remarks in p's files.
func shareNotes(p *pkgInfo) (l shareNoteList) {
	for _, f := range p.files {
		for _, g := range f.Comments {
			var n *shareNote
			for _, c := range g.List {
				if _, why, ok := strings.Cut(c.Text, "// sharecheck:"); ok {
					end := p.fset.Position(g.End())
					n = &shareNote{pos: c.Pos(), at: p.at(g.End()), next: fmt.Sprintf("%s:%d", p.file(end.Filename), end.Line+1), why: strings.TrimSpace(why)}
					l = append(l, n)
				} else if n != nil {
					n.why += " " + strings.TrimSpace(strings.TrimPrefix(c.Text, "//"))
				}
			}
		}
	}
	return l
}

// take is whether a remark says of what is at pos that it is in order. One says
// it of one comparison or one map.
func (l shareNoteList) take(pos token.Pos, p *pkgInfo) bool {
	at := p.at(pos)
	for _, n := range l {
		if !n.used && (n.at == at || n.next == at) {
			n.used = true
			return true
		}
	}
	return false
}

// empty is whether e is a structure of no values, which a comparison with asks
// whether there is one.
func empty(e ast.Expr) bool {
	c, ok := ast.Unparen(e).(*ast.CompositeLit)
	return ok && len(c.Elts) == 0
}

// comparesElements is the function of package slices that c calls and the type
// of the elements it compares with ==, or nil where c calls none.
func comparesElements(p *pkgInfo, c *ast.CallExpr) (string, types.Type) {
	s, ok := ast.Unparen(c.Fun).(*ast.SelectorExpr)
	if !ok || len(c.Args) == 0 {
		return "", nil
	}
	fn, ok := p.info.Uses[s.Sel].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "slices" {
		return "", nil
	}
	switch fn.Name() {
	case "Contains", "Index", "Equal", "Compact":
		if t, ok := p.info.Types[c.Args[0]].Type.Underlying().(*types.Slice); ok {
			return fn.Name(), t.Elem()
		}
	}
	return "", nil
}

// owned are a function's variables that hold data no function shares.
type owned struct {
	p    *pkgInfo
	r    shareRules
	vars map[types.Object]bool
}

// is reports whether the data e names is one's own: a variable's of those, a
// structure's in the function, or a part of such.
func (o owned) is(e ast.Expr) bool {
	for {
		switch x := ast.Unparen(e).(type) {
		case *ast.Ident:
			return o.vars[o.p.info.Uses[x]]
		case *ast.SelectorExpr:
			e = x.X
		case *ast.UnaryExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.CallExpr:
			return o.gives(x)
		default:
			return false
		}
	}
}

// ownVars are the variables of fd that only ever hold what r's owns give, or
// what fd makes itself.
func ownVars(p *pkgInfo, r shareRules, fd *ast.FuncDecl) owned {
	o := owned{p, r, map[types.Object]bool{}}
	bad := map[types.Object]bool{}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, l := range n.Lhs {
				id, ok := l.(*ast.Ident)
				if !ok {
					continue
				}
				v := p.info.Defs[id]
				if v == nil {
					v = p.info.Uses[id]
				}
				from := n.Rhs[0]
				if len(n.Rhs) == len(n.Lhs) {
					from = n.Rhs[i]
				}
				if o.gives(from) {
					o.vars[v] = true
				} else {
					bad[v] = true
				}
			}
		case *ast.ValueSpec:
			for i, id := range n.Names {
				// A variable of the structure itself is the function's.
				if v := p.info.Defs[id]; v != nil && len(n.Values) == 0 {
					if _, ok := v.Type().(*types.Pointer); !ok {
						o.vars[v] = true
					}
				} else if i < len(n.Values) && o.gives(n.Values[i]) {
					o.vars[v] = true
				}
			}
		}
		return true
	})
	for v := range bad {
		delete(o.vars, v)
	}
	return o
}

// gives reports whether e makes data that is one function's: a structure made
// here, or what r's owns give.
func (o owned) gives(e ast.Expr) bool {
	switch x := ast.Unparen(e).(type) {
	case *ast.CompositeLit:
		return true
	case *ast.UnaryExpr:
		if _, ok := ast.Unparen(x.X).(*ast.CompositeLit); ok && x.Op == token.AND {
			return true
		}
		return x.Op == token.AND && o.is(x.X)
	case *ast.CallExpr:
		var id *ast.Ident
		switch f := ast.Unparen(x.Fun).(type) {
		case *ast.Ident:
			id = f
		case *ast.SelectorExpr:
			id = f.Sel
		default:
			return false
		}
		if id.Name == "new" {
			return true
		}
		fn, ok := o.p.info.Uses[id].(*types.Func)
		if !ok {
			return false
		}
		n := fn.Name()
		if recv := fn.Type().(*types.Signature).Recv(); recv != nil {
			t := recv.Type()
			if ptr, ok := t.(*types.Pointer); ok {
				t = ptr.Elem()
			}
			if nt, ok := t.(*types.Named); ok {
				n = nt.Obj().Name() + "." + n
			}
		}
		return o.r.owns[n]
	}
	return false
}
