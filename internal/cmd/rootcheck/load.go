package main

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A pkgInfo is a package as it is built with one set of tags: its files,
// their types, and where the compiler puts what a line makes. It may be one with
// packages that use it.
type pkgInfo struct {
	dir   string
	fset  *token.FileSet
	files []*ast.File
	info  *types.Info
	pkg   *types.Package
	// pkgs are pkg and those outside it that were read with it (loadAll),
	// whose code calls pkg's: their names have the package's before them.
	pkgs map[*types.Package]bool
	// heapAt holds the positions, file:line, of which the compiler says that
	// something made there goes to Go's heap; movedAt, with the variable's
	// name after a space, those of the variables it moves there; stackAt,
	// with the type's, those of what is made on the stack, where a call was
	// inlined that makes it too.
	heapAt, movedAt, stackAt map[string]bool
	// notes is each line's reason for an exception (// gcroot: reason).
	notes map[string]string
	// noScript is each line's reason why the method it calls of an interface is none
	// that runs a script, though one of the type may, or why it prints a value of the
	// host's with none of its methods (// noscript: reason).
	noScript map[string]string
	// public are the packages that are taken for some that the host can import: a test's.
	public map[string]bool
	// testSets are the names of the variables and fields that a file sets which is not in
	// the build that is read: a test's, or another build's.
	testSets map[string]bool
	// inStorage is each line's reason why what checkStorage finds there is in order
	// (// elems: reason).
	inStorage map[string]string
	// said is what the compiler's -m says of each package of the module that was
	// built, those read and all they import.
	said map[string][]string
}

func (p *pkgInfo) at(pos token.Pos) string {
	q := p.fset.Position(pos)
	return p.file(q.Filename) + ":" + strconv.Itoa(q.Line)
}

// file is what a file is called: by its name in the package's directory, and
// with the directory's before it in another.
func (p *pkgInfo) file(name string) string {
	if d := filepath.Dir(name); d != p.dir {
		return filepath.Base(d) + "/" + filepath.Base(name)
	}
	return filepath.Base(name)
}

// name is an object's, with its package's before it where that is not p's own
// but was read with it.
func (p *pkgInfo) name(o types.Object, name string) string {
	if o.Pkg() != p.pkg && p.pkgs[o.Pkg()] {
		return o.Pkg().Name() + "." + name
	}
	return name
}

// typeName is t's name, or that of what it points to, as name says it.
func (p *pkgInfo) typeName(t types.Type) string {
	if a, ok := types.Unalias(t).(*types.Pointer); ok {
		t = a.Elem()
	}
	if n, ok := types.Unalias(t).(*types.Named); ok {
		return p.name(n.Obj(), n.Obj().Name())
	}
	return ""
}

// pkgOf is the package a file is of.
func (p *pkgInfo) pkgOf(f *ast.File) *types.Package {
	for _, d := range f.Decls {
		var id *ast.Ident
		switch d := d.(type) {
		case *ast.FuncDecl:
			id = d.Name
		case *ast.GenDecl:
			for _, s := range d.Specs {
				switch s := s.(type) {
				case *ast.TypeSpec:
					id = s.Name
				case *ast.ValueSpec:
					id = s.Names[0]
				}
			}
		}
		if id != nil {
			if o := p.info.Defs[id]; o != nil {
				return o.Pkg()
			}
		}
	}
	return p.pkg
}

// global reports whether o is a package's, of those read.
func (p *pkgInfo) global(o types.Object) bool {
	return p.pkgs[o.Pkg()] && o.Parent() == o.Pkg().Scope()
}

var escapes = regexp.MustCompile(`^((?:[A-Za-z]:)?[^:]+):(\d+):\d+: (?:moved to heap: (\w+)|.* escapes to heap$|(?:new\(|&)(\w+)\b.* does not escape$)`)

// load type-checks the package in dir, built with tags, by the standard
// library alone: its imports are read from the export data go list names.
func load(dir, tags string) (*pkgInfo, error) { return loadAll(dir, tags) }

// loadAll is load of the package in dir and of those in the directories
// outside, which use it, and of all that lie between, as one: a type or a
// function of dir's is the same in each.
func loadAll(dir, tags string, outside ...string) (*pkgInfo, error) {
	return loadEdited(dir, tags, nil, outside...)
}

// loadEdited is loadAll with the text of some files, by their names, in place of what they
// have. A line is to stay the line it was: what the compiler says is of the files.
func loadEdited(dir, tags string, edited map[string][]byte, outside ...string) (*pkgInfo, error) {
	run := func(dir string, args ...string) (string, string, error) {
		cmd := exec.Command("go", args...)
		var out, errs strings.Builder
		cmd.Dir, cmd.Stdout, cmd.Stderr = dir, &out, &errs
		err := cmd.Run()
		if err != nil {
			err = fmt.Errorf("go %s: %v\n%s%s", strings.Join(args, " "), err, &out, &errs)
		}
		return out.String(), errs.String(), err
	}
	dirs := append([]string{dir}, outside...)
	for i, d := range dirs {
		d, err := filepath.Abs(d)
		if err != nil {
			return nil, err
		}
		dirs[i] = d
	}
	p := &pkgInfo{dir: dirs[0], fset: token.NewFileSet(), heapAt: map[string]bool{}, movedAt: map[string]bool{},
		stackAt: map[string]bool{}, notes: map[string]string{}, noScript: map[string]string{}, testSets: map[string]bool{}, inStorage: map[string]string{}, pkgs: map[*types.Package]bool{}, said: map[string][]string{}}
	p.info = &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{},
		Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{},
		Implicits: map[ast.Node]types.Object{}, Instances: map[*ast.Ident]types.Instance{},
	}
	// The packages, each after what it imports, and those that use dir's. The one
	// build that makes the export data says what -m does as well, so that nothing is
	// compiled once with it and once without; the flag being the same whatever is
	// read, Go's build cache has the answer for the next. The cache has it as it was
	// printed, the files' names relative to where go ran first: so it runs in the
	// module's root always, with the flag as nobody else spells it.
	self, _, err := run(p.dir, "list", "-tags="+tags, "-f", "{{.ImportPath}}|{{.Module.Path}}|{{.Module.Dir}}", ".")
	if err != nil {
		return nil, err
	}
	of := strings.SplitN(strings.TrimSpace(self), "|", 3)
	self, module, root := of[0], of[1], of[2]
	exports, uses, paths := map[string]string{}, map[string]string{self: p.dir}, []string{self}
	out, said, err := run(root, append([]string{"list", "-tags=" + tags, "-export", "-deps", "-gcflags=" + module + "/...=-m=1",
		"-f", "{{.ImportPath}}|{{.Export}}|{{.Dir}}|{{join .Imports \" \"}}"}, dirs...)...)
	if err != nil {
		return nil, err
	}
	for _, l := range strings.Split(out, "\n") {
		f := strings.SplitN(strings.TrimSpace(l), "|", 4)
		if len(f) < 4 {
			continue
		}
		exports[f[0]] = f[1]
		for _, i := range strings.Fields(f[3]) {
			if uses[i] != "" && uses[f[0]] == "" && f[0] != self {
				uses[f[0]], paths = f[2], append(paths, f[0])
			}
		}
	}
	path := ""
	for _, l := range strings.Split(said, "\n") {
		if of, ok := strings.CutPrefix(l, "# "); ok {
			path = strings.TrimSpace(of)
		} else if l != "" {
			p.said[path] = append(p.said[path], l)
		}
	}
	from := &sources{read: map[string]*types.Package{}, exported: importer.ForCompiler(p.fset, "gc", func(path string) (io.ReadCloser, error) {
		if a := exports[path]; a != "" {
			return os.Open(a)
		}
		return nil, os.ErrNotExist
	})}
	for _, path := range paths {
		dir := uses[path]
		own := 0
		for _, l := range p.said[path] {
			file, _, ok := strings.Cut(l, ".go:")
			if file += ".go"; !filepath.IsAbs(file) {
				file = filepath.Join(root, file)
			}
			if !ok || filepath.Dir(file) != dir {
				continue // another package's, inlined
			}
			own++
			m := escapes.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			at := p.file(file) + ":" + m[2]
			switch {
			case m[4] != "":
				p.stackAt[at+" "+m[4]] = true
				continue
			case m[3] != "":
				p.movedAt[at+" "+m[3]] = true
			}
			p.heapAt[at] = true
		}
		if own == 0 {
			// It says something of every function. Silence would read as a
			// package that has nothing in Go's heap.
			return nil, fmt.Errorf("the compiler's -m of %s says nothing of its files", path)
		}
		ctx := build.Default
		if tags != "" {
			ctx.BuildTags = strings.Split(tags, ",")
		}
		bp, err := ctx.ImportDir(dir, 0)
		if err != nil {
			return nil, err
		}
		var files []*ast.File
		for _, n := range bp.GoFiles {
			var src any
			if b := edited[filepath.Join(dir, n)]; b != nil {
				src = b
			}
			f, err := parser.ParseFile(p.fset, filepath.Join(dir, n), src, parser.ParseComments|parser.SkipObjectResolution)
			if err != nil {
				return nil, err
			}
			files = append(files, f)
			for _, g := range f.Comments {
				for _, c := range g.List {
					if _, why, ok := strings.Cut(c.Text, "gcroot:"); ok {
						p.notes[p.at(c.Pos())] = strings.TrimSpace(why)
					} else if _, why, ok := strings.Cut(c.Text, "noscript:"); ok {
						p.noScript[p.at(c.Pos())] = strings.TrimSpace(why)
					} else if _, why, ok := strings.Cut(c.Text, "// elems:"); ok {
						p.inStorage[p.at(c.Pos())] = strings.TrimSpace(why)
					}
				}
			}
		}
		for _, n := range slices.Concat(bp.TestGoFiles, bp.XTestGoFiles, bp.IgnoredGoFiles) {
			if newer, err := needsNewerGo(filepath.Join(dir, n)); err != nil {
				return nil, err
			} else if newer {
				continue
			}
			f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, n), nil, parser.SkipObjectResolution)
			if err != nil {
				return nil, err
			}
			p.setIn(f)
		}
		pkg, err := (&types.Config{Importer: from}).Check(path, p.fset, files, p.info)
		if err != nil {
			return nil, err
		}
		if p.pkg == nil {
			p.pkg = pkg
		}
		p.files, p.pkgs[pkg], from.read[path] = append(p.files, files...), true, pkg
	}
	return p, nil
}

// needsNewerGo reports whether a file is built only with a Go newer than this
// program's, whose language its parser refuses. The package clause, which any Go
// parses, comes after the constraint that says so.
func needsNewerGo(file string) (bool, error) {
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.PackageClauseOnly|parser.ParseComments)
	if err != nil {
		return false, err
	}
	for _, g := range f.Comments {
		for _, c := range g.List {
			if c.Pos() < f.Package && constraint.IsGoBuild(c.Text) {
				x, err := constraint.Parse(c.Text)
				if err != nil {
					return false, err
				}
				v := constraint.GoVersion(x)
				return v != "" && !slices.Contains(build.Default.ReleaseTags, v), nil
			}
		}
	}
	return false, nil
}

// setIn notes what a file sets by an assignment or in a literal.
func (p *pkgInfo) setIn(f *ast.File) {
	name := func(e ast.Expr) {
		switch x := ast.Unparen(e).(type) {
		case *ast.Ident:
			p.testSets[x.Name] = true
		case *ast.SelectorExpr:
			p.testSets[x.Sel.Name] = true
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if x.Tok == token.ASSIGN {
				for _, l := range x.Lhs {
					name(l)
				}
			}
		case *ast.KeyValueExpr:
			name(x.Key)
		}
		return true
	})
}

// sources imports the packages read from their source, and the others as they
// were built.
type sources struct {
	read     map[string]*types.Package
	exported types.Importer
}

func (s *sources) Import(path string) (*types.Package, error) {
	if p := s.read[path]; p != nil {
		return p, nil
	}
	return s.exported.Import(path)
}
