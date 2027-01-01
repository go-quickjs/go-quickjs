package main

import (
	"bufio"
	"fmt"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
	run := func(dir string, args ...string) (string, error) {
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			err = fmt.Errorf("go %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out), err
	}
	if len(outside) != 0 {
		for i, d := range append([]string{dir}, outside...) {
			d, err := filepath.Abs(d)
			if err != nil {
				return nil, err
			}
			if i == 0 {
				dir = d
			} else {
				outside[i-1] = d
			}
		}
	}
	p := &pkgInfo{dir: filepath.Clean(dir), fset: token.NewFileSet(), heapAt: map[string]bool{}, movedAt: map[string]bool{},
		stackAt: map[string]bool{}, notes: map[string]string{}, pkgs: map[*types.Package]bool{}}
	p.info = &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{},
		Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{},
		Implicits: map[ast.Node]types.Object{}, Instances: map[*ast.Ident]types.Instance{},
	}
	// The packages, each after what it imports, and those that use dir's.
	self, err := run(dir, "list", "-tags="+tags, "-f", "{{.ImportPath}}", ".")
	if err != nil {
		return nil, err
	}
	self = strings.TrimSpace(self)
	exports, uses, dirs := map[string]string{}, map[string]string{self: p.dir}, []string{self}
	for _, d := range append([]string{dir}, outside...) {
		out, err := run(d, "list", "-tags="+tags, "-export", "-deps", "-f", "{{.ImportPath}}|{{.Export}}|{{.Dir}}|{{join .Imports \" \"}}", ".")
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
					uses[f[0]], dirs = f[2], append(dirs, f[0])
				}
			}
		}
	}
	from := &sources{read: map[string]*types.Package{}, exported: importer.ForCompiler(p.fset, "gc", func(path string) (io.ReadCloser, error) {
		if a := exports[path]; a != "" {
			return os.Open(a)
		}
		return nil, os.ErrNotExist
	})}
	for _, path := range dirs {
		dir := uses[path]
		esc, err := run(dir, "build", "-o", os.DevNull, "-tags="+tags, "-gcflags=-m", ".")
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(esc) == "" {
			// It says something of every function. Silence would read as a
			// package that has nothing in Go's heap.
			return nil, fmt.Errorf("go build -gcflags=-m in %s says nothing", dir)
		}
		for sc := bufio.NewScanner(strings.NewReader(esc)); sc.Scan(); {
			m := escapes.FindStringSubmatch(sc.Text())
			if m == nil {
				continue
			}
			file := filepath.Join(dir, m[1])
			if filepath.IsAbs(m[1]) {
				file = m[1]
			}
			if filepath.Dir(file) != filepath.Clean(dir) {
				continue // another package's, inlined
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
			f, err := parser.ParseFile(p.fset, filepath.Join(dir, n), nil, parser.ParseComments|parser.SkipObjectResolution)
			if err != nil {
				return nil, err
			}
			files = append(files, f)
			for _, g := range f.Comments {
				for _, c := range g.List {
					if _, why, ok := strings.Cut(c.Text, "gcroot:"); ok {
						p.notes[p.at(c.Pos())] = strings.TrimSpace(why)
					}
				}
			}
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
