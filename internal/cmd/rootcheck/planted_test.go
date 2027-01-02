package main

import (
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// planted are functions that call a script, or code of the host's, by a value of a named
// function type, by a number of a routine's, or by what Go's type switch finds.
var planted = set("Runtime.hostCall", "Runtime.nativeRestart", "Runtime.nativeRestartDeep", "Runtime.callNative",
	"Runtime.callClosure", "Runtime.jitRegEnter", "nativeCallMiss", "Runtime.nativeEndFrame")

// plantedOutside are those of the packages around package vm: the call of a function that
// the host gave, by its type, and a function of the engine's own that is called that way.
// One of a function's literals at most: the plant is a literal too, and they are numbered.
var plantedOutside = set("quickjs.callListed", "quickjs.goCall.call", "stdlib.webAPIs$4")

// TestPlantedIsFound holds the check to what it finds: with a reference in each function of
// planted that is used after its last call, and one that is used by what it defers, it finds
// both in every one. A platform without native handlers lacks some of these functions, or
// has one that calls nothing. The packages around are read with package vm.
func TestPlantedIsFound(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles package vm with -gcflags=-m and type-checks it, twice")
	}
	t.Parallel()
	ofModule(t)
	for _, c := range []struct {
		tags    string
		outside []string
		planted map[string]bool
	}{{"quickjs_jit", nil, planted}, {"quickjs_jit,quickjs_wasm", around, plantedOutside}} {
		t.Run(fmt.Sprintf("tags=%s outside=%v", c.tags, c.outside != nil), func(t *testing.T) {
			// Serial: one of these readings, which nobody else uses, is in memory at a time.
			p, err := loaded(c.tags, "internal/vm", c.outside...)
			if err != nil {
				t.Fatal(err)
			}
			edited, err := plant(p, c.planted)
			if err != nil {
				t.Fatal(err)
			}
			code, err := built(c.tags)
			if err != nil {
				t.Fatal(err)
			}
			dirs := make([]string, len(c.outside))
			for i, d := range c.outside {
				dirs[i] = fromRoot(d)
			}
			q, err := code.read(edited, fromRoot("internal/vm"), dirs...)
			if err != nil {
				t.Fatal(err)
			}
			clear(q.notes) // a function's line, where they are put, may say why its parameters are kept
			r := vmRules()
			r.words = false
			found := map[string]bool{}
			for _, h := range check(q, r) {
				found[h.fn+": "+h.name] = true
			}
			have := map[string]bool{}
			g, done := linked(p, r)
			defer done()
			for _, f := range g.fns {
				if f.body() != nil {
					ast.Inspect(f.body(), func(n ast.Node) bool {
						_, calls := n.(*ast.CallExpr)
						have[f.name] = have[f.name] || calls
						return true
					})
				}
			}
			for n := range c.planted {
				if !have[n] && !allCode(t) {
					continue
				}
				for _, v := range []string{"zzAfter", "zzAtEnd"} {
					if !found[n+": "+v] {
						t.Errorf("%s: a reference in a variable of it, %s, is not found", n, v)
					}
				}
			}
		})
	}
}

// plant gives the files of p that have a function of way, with two references more in each:
// zzAfter, used before it returns, and zzAtEnd, by what it defers.
func plant(p *pkgInfo, way map[string]bool) (map[string][]byte, error) {
	type insert struct {
		at, cut int // the bytes there that it takes the place of
		text    string
	}
	in := map[string][]insert{}
	src := map[string][]byte{}
	text := func(pos, end token.Pos) string {
		q := p.fset.Position(pos)
		return string(src[q.Filename][q.Offset : q.Offset+int(end-pos)])
	}
	g, done := linked(p, vmRules())
	defer done()
	for _, f := range g.fns {
		b := f.body()
		if !way[f.name] || b == nil {
			continue
		}
		file := p.fset.Position(b.Pos()).Filename
		if src[file] == nil {
			t, err := os.ReadFile(file)
			if err != nil {
				return nil, err
			}
			src[file] = t
			if f.pkg != p.pkg {
				end := slices.IndexFunc(p.files, func(a *ast.File) bool { return p.fset.Position(a.Pos()).Filename == file })
				at := p.files[end].Name.End()
				in[file] = append(in[file], insert{p.fset.Position(at).Offset, 0, fmt.Sprintf("; import zzvm %q", p.pkg.Path())})
			}
		}
		add := func(pos token.Pos, cut int, text string) {
			in[file] = append(in[file], insert{p.fset.Position(pos).Offset, cut, text})
		}
		of := ""
		if f.pkg != p.pkg {
			of = "zzvm."
		}
		add(b.Lbrace+1, 0, fmt.Sprintf(" zzAfter, zzAtEnd := %[1]sZZMade(), %[1]sZZMade(); defer func() { %[1]sZZUse(zzAtEnd) }(); ", of))
		var results []string
		var typ *ast.FuncType
		if f.lit != nil {
			typ = f.lit.Type
		} else {
			typ = f.decl.Type
		}
		if typ.Results != nil {
			for _, r := range typ.Results.List {
				for range max(1, len(r.Names)) {
					results = append(results, text(r.Type.Pos(), r.Type.End()))
				}
			}
		} else {
			add(b.Rbrace, 0, fmt.Sprintf("; %sZZUse(zzAfter) ", of))
		}
		ast.Inspect(b, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.ReturnStmt:
				if len(n.Results) == 0 {
					add(n.Pos(), 0, fmt.Sprintf("{ %sZZUse(zzAfter); ", of))
					add(n.End(), 0, " }")
					break
				}
				decl, names := "{ ", make([]string, len(results))
				for i, t := range results {
					names[i] = "zzResult" + strconv.Itoa(i)
					decl += "var " + names[i] + " " + t + "; "
				}
				all := strings.Join(names, ", ")
				add(n.Pos(), len("return"), decl+all+" =")
				add(n.End(), 0, fmt.Sprintf("; %sZZUse(zzAfter); return %s }", of, all))
			}
			return true
		})
	}
	edited := map[string][]byte{}
	for file, l := range in {
		slices.SortStableFunc(l, func(a, b insert) int { return a.at - b.at })
		var out []byte
		at := 0
		for _, i := range l {
			out = append(append(out, src[file][at:i.at]...), i.text...)
			at = i.at + i.cut
		}
		edited[file] = append(out, src[file][at:]...)
	}
	if len(edited) == 0 {
		return nil, fmt.Errorf("none of the functions is in %s, or around it", p.dir)
	}
	// Where they come from, in a file of the package's.
	file := p.fset.Position(p.files[0].Pos()).Filename
	if edited[file] == nil {
		t, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		edited[file] = t
	}
	edited[file] = append(edited[file], "\nfunc ZZMade() Value { return zzMade }\nfunc ZZUse(v Value) { zzMade = v }\nvar zzMade Value\n"...)
	return edited, nil
}
