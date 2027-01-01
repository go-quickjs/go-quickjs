package main

import (
	"bufio"
	"bytes"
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
// their types, and where the compiler puts what a line makes.
type pkgInfo struct {
	dir   string
	fset  *token.FileSet
	files []*ast.File
	info  *types.Info
	pkg   *types.Package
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
	return filepath.Base(q.Filename) + ":" + strconv.Itoa(q.Line)
}

var escapes = regexp.MustCompile(`^((?:[A-Za-z]:)?[^:]+):(\d+):\d+: (?:moved to heap: (\w+)|.* escapes to heap$|(?:new\(|&)(\w+)\b.* does not escape$)`)

// load type-checks the package in dir, built with tags, by the standard
// library alone: its imports are read from the export data go list names.
func load(dir, tags string) (*pkgInfo, error) {
	run := func(args ...string) ([]byte, error) {
		cmd := exec.Command("go", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			err = fmt.Errorf("go %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out, err
	}
	out, err := run("list", "-tags="+tags, "-export", "-deps", "-f", "{{.ImportPath}}={{.Export}}", ".")
	if err != nil {
		return nil, err
	}
	exports := map[string]string{}
	for _, l := range strings.Split(string(out), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), "="); ok && v != "" {
			exports[k] = v
		}
	}
	name, err := run("list", "-tags="+tags, "-f", "{{.ImportPath}}", ".")
	if err != nil {
		return nil, err
	}
	p := &pkgInfo{dir: dir, fset: token.NewFileSet(), heapAt: map[string]bool{}, movedAt: map[string]bool{}, stackAt: map[string]bool{}, notes: map[string]string{}}
	esc, err := run("build", "-tags="+tags, "-gcflags=-m", ".")
	if err != nil {
		return nil, err
	}
	for sc := bufio.NewScanner(bytes.NewReader(esc)); sc.Scan(); {
		if m := escapes.FindStringSubmatch(sc.Text()); m != nil {
			at := filepath.Base(m[1]) + ":" + m[2]
			switch {
			case m[4] != "":
				p.stackAt[at+" "+m[4]] = true
				continue
			case m[3] != "":
				p.movedAt[at+" "+m[3]] = true
			}
			p.heapAt[at] = true
		}
	}
	ctx := build.Default
	if tags != "" {
		ctx.BuildTags = strings.Split(tags, ",")
	}
	bp, err := ctx.ImportDir(dir, 0)
	if err != nil {
		return nil, err
	}
	for _, n := range bp.GoFiles {
		f, err := parser.ParseFile(p.fset, filepath.Join(dir, n), nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		p.files = append(p.files, f)
		for _, g := range f.Comments {
			for _, c := range g.List {
				if _, why, ok := strings.Cut(c.Text, "gcroot:"); ok {
					p.notes[p.at(c.Pos())] = strings.TrimSpace(why)
				}
			}
		}
	}
	p.info = &types.Info{
		Types: map[ast.Expr]types.TypeAndValue{}, Defs: map[*ast.Ident]types.Object{},
		Uses: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{},
		Implicits: map[ast.Node]types.Object{},
	}
	conf := types.Config{Importer: importer.ForCompiler(p.fset, "gc", func(path string) (io.ReadCloser, error) {
		if a, ok := exports[path]; ok {
			return os.Open(a)
		}
		return nil, os.ErrNotExist
	})}
	p.pkg, err = conf.Check(strings.TrimSpace(string(name)), p.fset, p.files, p.info)
	return p, err
}
