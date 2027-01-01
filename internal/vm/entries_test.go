package vm

import (
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"slices"
	"strings"
	"testing"
)

// entriesRunNone are the exported functions that, by the calls their code
// names, reach one that makes a frame, and make none, each with why. A
// function whose own calls do run script is not listed: it defers
// hostLeave.
var entriesRunNone = map[string]string{
	"New":                    "it makes the built-ins, whose bodies the calls are in",
	"Runtime.NewRealm":       "it makes the built-ins, whose bodies the calls are in",
	"Runtime.NewHostRealm":   "it makes the built-ins, whose bodies the calls are in",
	"HostErrorClass":         "it makes a constructor, whose body the calls are in",
	"HostDefineLazyGlobal":   "it makes a getter and a setter, whose bodies the calls are in",
	"Runtime.NewHostPromise": "it makes the resolving functions, whose bodies the calls are in",
	"Runtime.ToString":       "an object, which alone is converted by a call, is objectToString's",
	"Runtime.ToNumber":       "an object, which alone is converted by a call, is objectToNumber's",
	"Runtime.OwnKeys":        "only a proxy's or a module namespace's keys run anything, which scriptKeys guards",
}

// entriesAnswerFirst are the calls exported functions make before they
// defer hostLeave that name a way to a frame, each with why none is made.
var entriesAnswerFirst = map[string]string{
	"Runtime.LooseEquals > Runtime.looseEquals": "of two objects or of none, where nothing is converted by a call",
}

// TestEntriesGuardTheirFrames holds that each exported function of the
// package through which a host's call may run script, and so make frames,
// defers hostLeave before it does: a panic, or the goroutine's exit, that
// unwinds the frames is recorded there (Unwound). It reads the package's
// code: an exported function, a method or a host hook (host_hooks.go) from
// which a function that makes a frame -- one that raises the frame depth --
// is reached by the calls the code names, without passing one that defers
// hostLeave, fails, unless entriesRunNone says why it makes none; and so
// does a call that reaches one made before the function's own hostLeave,
// unless entriesAnswerFirst does. So a new entry needs the guard or a
// reason.
//
// A call of a function in a variable or a field is not followed, but for
// the package's hooks: a host's function may panic there with no frame of
// the runtime's under it, and a script's is reached by the names above.
// Nor is frameAt, which makes the frames native code's levels under way
// were entered without, and runs nothing.
//
// Each build reads its own code, with the JIT's or without.
func TestEntriesGuardTheirFrames(t *testing.T) {
	t.Parallel()
	usedNone, usedFirst := map[string]bool{}, map[string]bool{}
	var tags []string
	if jitBuilt {
		tags = []string{"quickjs_jit"}
	}
	g := readCallGraph(t, tags)
	if len(g.frames) == 0 || len(g.guards) == 0 {
		t.Fatal("no function that makes a frame, or none that defers hostLeave: the test looks for nothing")
	}
	for _, e := range g.entries {
		name := g.name(e)
		if at, ok := g.guards[e]; ok {
			for _, c := range g.calls[e] {
				way := g.wayToFrame(c.fn)
				if c.at > at || way == nil {
					continue
				}
				if k := name + " > " + g.name(c.fn); entriesAnswerFirst[k] != "" {
					usedFirst[k] = true
				} else {
					t.Errorf("%s calls %s before it defers hostLeave, which may make a frame: %s", name, g.name(c.fn), strings.Join(way, " > "))
				}
			}
			continue
		}
		way := g.wayToFrame(e)
		switch {
		case way == nil:
		case entriesRunNone[name] != "":
			usedNone[name] = true
		default:
			t.Errorf("%s may make a frame and does not defer hostLeave: %s", name, strings.Join(way, " > "))
		}
	}
	if jitBuilt {
		return
	}
	for name := range entriesRunNone {
		if !usedNone[name] {
			t.Errorf("entriesRunNone lists %s, which reaches no frame: take it off", name)
		}
	}
	for k := range entriesAnswerFirst {
		if !usedFirst[k] {
			t.Errorf("entriesAnswerFirst lists %s, which is no such call: take it off", k)
		}
	}
}

// callGraph is the package's functions and hooks, and the calls each names.
type callGraph struct {
	calls   map[types.Object][]namedCall
	entries []types.Object             // the exported ones
	frames  map[types.Object]bool      // those that raise the frame depth
	guards  map[types.Object]token.Pos // where those that do defer hostLeave

	handlers map[types.Object]bool   // those that call a handler by its table
	levels   map[types.Object]bool   // those that have a generator run as a level's own (generator.level)
	closes   map[types.Object]bool   // those that set Runtime.below to belowHolds
	files    map[types.Object]string // where each is
}

// namedCall is a function a function's code names, and where.
type namedCall struct {
	fn types.Object
	at token.Pos
}

// name is a function's name, a method's with its receiver's type.
func (g *callGraph) name(o types.Object) string {
	if s, ok := o.Type().(*types.Signature); ok && s.Recv() != nil {
		t := s.Recv().Type()
		if p, ok := t.(*types.Pointer); ok {
			t = p.Elem()
		}
		if n, ok := t.(*types.Named); ok {
			return n.Obj().Name() + "." + o.Name()
		}
	}
	return o.Name()
}

// wayToFrame is a shortest way by the calls the code names from o to a
// function that makes a frame, or nil: none past a function that defers
// hostLeave, nor through frameAt.
func (g *callGraph) wayToFrame(o types.Object) []string {
	type step struct {
		fn   types.Object
		from *step
	}
	seen := map[types.Object]bool{o: true}
	for queue := []*step{{o, nil}}; len(queue) != 0; queue = queue[1:] {
		s := queue[0]
		if _, ok := g.guards[s.fn]; ok || s.fn.Name() == "frameAt" {
			continue
		}
		if g.frames[s.fn] {
			var way []string
			for ; s != nil; s = s.from {
				way = append(way, g.name(s.fn))
			}
			slices.Reverse(way)
			return way
		}
		for _, c := range g.calls[s.fn] {
			if !seen[c.fn] {
				seen[c.fn] = true
				queue = append(queue, &step{c.fn, s})
			}
		}
	}
	return nil
}

// readCallGraph reads the package's code as built with tags.
func readCallGraph(t *testing.T, tags []string) *callGraph {
	t.Helper()
	ctx := build.Default
	ctx.BuildTags = tags
	bp, err := ctx.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range bp.GoFiles {
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	info := &types.Info{Uses: map[*ast.Ident]types.Object{}, Defs: map[*ast.Ident]types.Object{}}
	conf := types.Config{Importer: emptyImporter{}, Error: func(error) {}}
	pkg, _ := conf.Check("vm", fset, files, info)

	g := &callGraph{calls: map[types.Object][]namedCall{}, frames: map[types.Object]bool{}, guards: map[types.Object]token.Pos{},
		handlers: map[types.Object]bool{}, levels: map[types.Object]bool{}, closes: map[types.Object]bool{}, files: map[types.Object]string{}}
	level, _, _ := types.LookupFieldOrMethod(pkg.Scope().Lookup("generator").Type(), true, pkg, "level")
	isFalse := func(e ast.Expr) bool {
		x, ok := e.(*ast.Ident)
		return ok && x.Name == "false"
	}
	read := func(o types.Object, body *ast.BlockStmt) {
		if o.Exported() {
			g.entries = append(g.entries, o)
		}
		g.files[o] = fset.File(body.Pos()).Name()
		for _, s := range body.List {
			if d, ok := s.(*ast.DeferStmt); ok {
				if f, ok := d.Call.Fun.(*ast.SelectorExpr); ok && f.Sel.Name == "hostLeave" {
					g.guards[o] = d.Pos()
					if x, ok := d.Call.Args[0].(*ast.CallExpr); !ok || x.Fun.(*ast.SelectorExpr).Sel.Name != "hostEnter" {
						t.Errorf("%s: hostLeave is not given what hostEnter gives", fset.Position(d.Pos()))
					}
				}
			}
		}
		ast.Inspect(body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				fn := ast.Unparen(n.Fun)
				if x, ok := fn.(*ast.IndexExpr); ok {
					if table, ok := x.X.(*ast.Ident); ok && strings.HasSuffix(table.Name, "Table") {
						if _, ok := info.Uses[table].(*types.Var); ok {
							g.handlers[o] = true
						}
					}
				}
			case *ast.AssignStmt:
				for i, x := range n.Lhs {
					if x, ok := x.(*ast.SelectorExpr); ok && info.Uses[x.Sel] == level && level != nil && !isFalse(n.Rhs[min(i, len(n.Rhs)-1)]) {
						g.levels[o] = true
					}
					if x, ok := x.(*ast.SelectorExpr); ok && x.Sel.Name == "below" {
						if to, ok := n.Rhs[min(i, len(n.Rhs)-1)].(*ast.Ident); ok && to.Name == "belowHolds" {
							g.closes[o] = true
						}
					}
				}
			case *ast.Ident:
				switch u := info.Uses[n].(type) {
				case *types.Func:
					g.calls[o] = append(g.calls[o], namedCall{u.Origin(), n.Pos()})
				case *types.Var:
					// A hook: a variable of the package's an init gives a
					// function.
					if u.Pkg() != nil && u.Parent() == u.Pkg().Scope() {
						g.calls[o] = append(g.calls[o], namedCall{u, n.Pos()})
					}
				}
			case *ast.IncDecStmt:
				if f, ok := n.X.(*ast.SelectorExpr); ok && f.Sel.Name == "frameDepth" && n.Tok == token.INC {
					g.frames[o] = true
				}
			}
			return true
		})
	}
	for _, f := range files {
		for _, d := range f.Decls {
			d, ok := d.(*ast.FuncDecl)
			if !ok || d.Body == nil {
				continue
			}
			if d.Name.Name != "init" {
				read(info.Defs[d.Name], d.Body)
				continue
			}
			ast.Inspect(d.Body, func(n ast.Node) bool {
				if a, ok := n.(*ast.AssignStmt); ok {
					for i, l := range a.Lhs {
						id, ok := l.(*ast.Ident)
						if !ok || i >= len(a.Rhs) {
							continue
						}
						if f, ok := a.Rhs[i].(*ast.FuncLit); ok && info.Uses[id] != nil {
							read(info.Uses[id], f.Body)
						}
					}
				}
				return true
			})
		}
	}
	return g
}

// emptyImporter gives every package but unsafe with nothing in it: what the
// code takes from another has no type, which is no error here.
type emptyImporter struct{}

func (emptyImporter) Import(path string) (*types.Package, error) {
	if path == "unsafe" {
		return types.Unsafe, nil
	}
	p := types.NewPackage(path, path[strings.LastIndex(path, "/")+1:])
	p.MarkComplete()
	return p, nil
}
