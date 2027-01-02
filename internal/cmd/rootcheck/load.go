package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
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
	// inStores is the same of what checkStores finds (// store: reason).
	inStores map[string]string
	// said is what the compiler's -m says of each package of the module that was
	// built, those read and all they import.
	said map[string][]string
	// pads says that the build has the layout's pads, assembly that is written for the
	// platforms whose layout is locked and left out on the others.
	pads bool
	// known is what has been worked out of it.
	known known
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

// A target is what packages are built for: a platform and tags, with commas between.
type target struct{ os, arch, tags string }

func (t target) String() string { return strings.TrimSpace(t.os + "/" + t.arch + " " + t.tags) }

// here is the platform that go builds for, unless it is told another, with tags.
func here(tags string) target { return target{build.Default.GOOS, build.Default.GOARCH, tags} }

// load type-checks the package in dir, built with tags, by the standard
// library alone: its imports are read from the export data go list names.
func load(dir, tags string) (*pkgInfo, error) { return loadAll(dir, tags) }

// loadAll is load of the package in dir and of those in the directories
// outside, which use it, and of all that lie between, as one: a type or a
// function of dir's is the same in each.
func loadAll(dir, tags string, outside ...string) (*pkgInfo, error) {
	c, err := compile(here(tags), append([]string{dir}, outside...)...)
	if err != nil {
		return nil, err
	}
	return c.read(nil, dir, outside...)
}

// A compiled is what go has built for a target: some packages of the module and all they
// import. Any of them can be read from it (read), as often as it is asked.
type compiled struct {
	target
	root  string            // the module's directory
	paths map[string]string // the packages asked for, by their directories
	pkgs  map[string]listed
	order []string // the packages, each after what it imports
	// said is what the compiler's -m says of each package of the module.
	said map[string][]string
	// again compiles the package at path once more and gives what -m says of it. Go's
	// build cache keeps a package and what was said of it as two entries, each dropped by
	// when it was used last, and a package whose lines alone are gone comes without a word.
	again func(path string) ([]string, error)
}

type listed struct {
	dir, export string // where it is, and the file of its export data
	imports     []string
}

// compile has go build the packages in dirs for t. The one build that makes the export
// data says what -m does as well, so that nothing is compiled once with it and once
// without; the flag being the same whatever is read, Go's build cache has the answer for
// the next. The cache has it as it was printed, the files' names relative to where go ran
// first: so it runs in the module's root always, with the flag as nobody else spells it.
func compile(t target, dirs ...string) (*compiled, error) {
	run := func(dir string, args ...string) (string, string, error) {
		cmd := exec.Command("go", args...)
		var out, errs strings.Builder
		cmd.Dir, cmd.Stdout, cmd.Stderr = dir, &out, &errs
		cmd.Env = append(cmd.Environ(), "GOOS="+t.os, "GOARCH="+t.arch)
		err := cmd.Run()
		if err != nil {
			err = fmt.Errorf("go %s, for %s: %v\n%s%s", strings.Join(args, " "), t, err, &out, &errs)
		}
		return out.String(), errs.String(), err
	}
	c := &compiled{target: t, paths: map[string]string{}, pkgs: map[string]listed{}}
	at := make([]string, len(dirs))
	for i, d := range dirs {
		d, err := filepath.Abs(d)
		if err != nil {
			return nil, err
		}
		at[i] = d
	}
	out, _, err := run(at[0], slices.Concat([]string{"list", "-tags=" + t.tags, "-f", "{{.ImportPath}}|{{.Module.Path}}|{{.Module.Dir}}"}, at)...)
	if err != nil {
		return nil, err
	}
	module := ""
	for i, l := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.SplitN(strings.TrimSpace(l), "|", 3)
		if len(f) < 3 || i >= len(at) {
			return nil, fmt.Errorf("go list of %d packages says %q", len(at), out)
		}
		c.paths[at[i]], module, c.root = f[0], f[1], f[2]
	}
	if len(c.paths) != len(at) {
		return nil, fmt.Errorf("go list has %d packages in %q", len(c.paths), at)
	}
	// list is go list of the packages at with what -m says, the compiler given more flags
	// for one package.
	list := func(more string, at ...string) (string, string, error) {
		over, err := os.MkdirTemp("", "rootcheck")
		if err != nil {
			return "", "", err
		}
		defer os.RemoveAll(over)
		overlay, err := unpadded(c.root, over)
		if err != nil {
			return "", "", err
		}
		args := []string{"list", "-overlay=" + overlay, "-tags=" + t.tags, "-deps", "-export", "-gcflags=" + module + "/...=-m=1"}
		if more != "" {
			args = append(args, "-gcflags="+more)
		}
		return run(c.root, slices.Concat(args, []string{"-f", "{{.ImportPath}}|{{.Export}}|{{.Dir}}|{{join .Imports \" \"}}"}, at)...)
	}
	c.again = func(path string) ([]string, error) {
		_, said, err := list(path+"=-m=1 "+uncached(), path)
		return saidOf(said)[path], err
	}
	// The standard library first and by itself: what comes after it for the other tags needs
	// the same, and go commands that run at once each compile it.
	out, _, err = run(c.root, slices.Concat([]string{"list", "-tags=" + t.tags, "-deps", "-f", "{{if .Standard}}{{.ImportPath}}{{end}}"}, at)...)
	if err != nil {
		return nil, err
	}
	if need := strings.Fields(out); len(need) != 0 {
		std(t.os+"/"+t.arch, func() { _, _, err = run(c.root, append([]string{"list", "-export"}, need...)...) })
	}
	if err != nil {
		return nil, err
	}
	out, said, err := list("", at...)
	if err != nil {
		return nil, err
	}
	for _, l := range strings.Split(out, "\n") {
		if f := strings.SplitN(strings.TrimSpace(l), "|", 4); len(f) == 4 {
			c.pkgs[f[0]] = listed{dir: f[2], export: f[1], imports: strings.Fields(f[3])}
			c.order = append(c.order, f[0])
		}
	}
	c.said = saidOf(said)
	return c, nil
}

// uncached is a flag of the compiler's that changes nothing it does, and that no build had
// before: the directory for imports by relative paths, of which a module has none.
func uncached() string { return fmt.Sprintf("-D=rootcheck%d", time.Now().UnixNano()) }

// saidOf is what go printed of its compiles, by the package each is of.
func saidOf(out string) map[string][]string {
	said, path := map[string][]string{}, ""
	for _, l := range strings.Split(out, "\n") {
		if of, ok := strings.CutPrefix(l, "# "); ok {
			path = strings.TrimSpace(of)
		} else if l != "" {
			said[path] = append(said[path], l)
		}
	}
	return said
}

// stds has what std has done.
var stds sync.Map

// std does once for a platform, while the others that ask wait.
func std(platform string, do func()) {
	once, _ := stds.LoadOrStore(platform, new(sync.Once))
	once.(*sync.Once).Do(do)
}

// unpadded writes into dir the overlay for go by which it builds the module in root as if the
// layout's pads were locked for no platform, and gives its name. The pads are code that never
// runs, whose length is all that package vm with the WebAssembly engine's tag and without it
// differ in where the layout is locked: with none, the two are one, and compiled once. What is
// read of the build, by its source, has them.
func unpadded(root, dir string) (string, error) {
	replace := map[string]string{}
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil // another module, which has no such directory
		} else if err != nil || d.Name() != "layoutpad_other.go" {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		// Built for every platform, and the others for none.
		text := regexp.MustCompile(`(?m)^//go:build .*$`).ReplaceAll(src, nil)
		for _, of := range []string{"layoutpad_*.go", "*_layoutpad_*.s"} {
			pads, err := filepath.Glob(filepath.Join(filepath.Dir(path), of))
			if err != nil {
				return err
			}
			for _, pad := range pads {
				replace[pad] = ""
			}
		}
		replace[path] = filepath.Join(dir, strconv.Itoa(len(replace))+".go")
		return os.WriteFile(replace[path], text, 0o666)
	})
	if err != nil {
		return "", err
	}
	text, err := json.Marshal(map[string]any{"Replace": replace})
	if err != nil {
		return "", err
	}
	name := filepath.Join(dir, "overlay.json")
	return name, os.WriteFile(name, text, 0o666)
}

// between are the packages to read for that in dir and those outside: it, and each that is
// one of these, or that they import, and that uses it; each after what it imports.
func (c *compiled) between(dir string, outside []string) ([]string, error) {
	path := func(dir string) (string, error) {
		d, err := filepath.Abs(dir)
		if p := c.paths[d]; p != "" || err != nil {
			return p, err
		}
		return "", fmt.Errorf("%s is none of the packages that were built for %s", dir, c.target)
	}
	self, err := path(dir)
	if err != nil {
		return nil, err
	}
	of := map[string]bool{}
	var add func(path string)
	add = func(path string) {
		if !of[path] {
			of[path] = true
			for _, i := range c.pkgs[path].imports {
				add(i)
			}
		}
	}
	for _, d := range outside {
		p, err := path(d)
		if err != nil {
			return nil, err
		}
		add(p)
	}
	l := []string{self}
	for _, p := range c.order {
		if p != self && of[p] && slices.ContainsFunc(c.pkgs[p].imports, func(i string) bool { return slices.Contains(l, i) }) {
			l = append(l, p)
		}
	}
	return l, nil
}

// read type-checks the package in dir and those outside, as loadAll has them, with the text
// of the files that edited names in place of what they have. A line is to stay the line it
// was: what the compiler says is of the files.
func (c *compiled) read(edited map[string][]byte, dir string, outside ...string) (*pkgInfo, error) {
	paths, err := c.between(dir, outside)
	if err != nil {
		return nil, err
	}
	p := &pkgInfo{dir: c.pkgs[paths[0]].dir, fset: token.NewFileSet(), heapAt: map[string]bool{}, movedAt: map[string]bool{},
		stackAt: map[string]bool{}, notes: map[string]string{}, noScript: map[string]string{}, testSets: map[string]bool{}, inStorage: map[string]string{}, inStores: map[string]string{}, pkgs: map[*types.Package]bool{}, said: maps.Clone(c.said)}
	p.info = &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{},
		Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{},
		Implicits: map[ast.Node]types.Object{}, Instances: map[*ast.Ident]types.Instance{},
	}
	from := &sources{read: map[string]*types.Package{}, exported: importer.ForCompiler(p.fset, "gc", func(path string) (io.ReadCloser, error) {
		if a := c.pkgs[path].export; a != "" {
			return os.Open(a)
		}
		return nil, os.ErrNotExist
	})}
	ctx := build.Default
	if ctx.GOOS != c.os || ctx.GOARCH != c.arch {
		ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled = c.os, c.arch, false // as go has it
	}
	if c.tags != "" {
		ctx.BuildTags = strings.Split(c.tags, ",")
	}
	for _, path := range paths {
		dir := c.pkgs[path].dir
		// take has p take what the compiler said of the package's own files, and
		// reports whether there was any.
		take := func(lines []string) bool {
			own := false
			for _, l := range lines {
				file, _, ok := strings.Cut(l, ".go:")
				if file += ".go"; !filepath.IsAbs(file) {
					file = filepath.Join(c.root, file)
				}
				if !ok || filepath.Dir(file) != dir {
					continue // another package's, inlined
				}
				own = true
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
			return own
		}
		if !take(p.said[path]) {
			if p.said[path], err = c.again(path); err != nil {
				return nil, err
			}
			if !take(p.said[path]) {
				// It says something of every function. Silence would read as a
				// package that has nothing in Go's heap.
				return nil, fmt.Errorf("the compiler's -m of %s says nothing of its files", path)
			}
		}
		bp, err := ctx.ImportDir(dir, 0)
		if err != nil {
			return nil, err
		}
		p.pads = p.pads || slices.ContainsFunc(bp.SFiles, func(n string) bool { return strings.Contains(n, "_layoutpad_") })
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
					text, why, ok := strings.Cut(c.Text, "// store:") // after another note of the line, or alone
					if ok {
						p.inStores[p.at(c.Pos())] = strings.TrimSpace(why)
					}
					if _, why, ok := strings.Cut(text, "gcroot:"); ok {
						p.notes[p.at(c.Pos())] = strings.TrimSpace(why)
					} else if _, why, ok := strings.Cut(text, "noscript:"); ok {
						p.noScript[p.at(c.Pos())] = strings.TrimSpace(why)
					} else if _, why, ok := strings.Cut(text, "// elems:"); ok {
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
		pkg, err := (&types.Config{Importer: from, Sizes: types.SizesFor("gc", c.arch)}).Check(path, p.fset, files, p.info)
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
