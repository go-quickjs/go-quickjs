package quickjs

import (
	"context"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// exits is code of the host's that ends its goroutine, as a test's FailNow does: an argument
// of a message, and a context.
type exits struct{ context.Context }

func (exits) String() string        { runtime.Goexit(); return "" }
func (exits) Done() <-chan struct{} { runtime.Goexit(); return nil }

// TestHostsExitIsNoted: where code of the host's ends the goroutine within a call that runs no
// script, the runtime has noted that the code never returned, and has nothing of the kind where
// it did.
func TestHostsExitIsNoted(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		call  func(r *Runtime, f *Value)
		exits bool
	}{
		{"a message", func(r *Runtime, _ *Value) { _ = r.ThrowTypeError("%v", r) }, false},
		{"an argument of a message", func(r *Runtime, _ *Value) { _ = r.ThrowTypeError("%v", exits{}) }, true},
		{"a context", func(_ *Runtime, f *Value) { _, _ = f.CallContext(t.Context()) }, false},
		{"a context's method", func(_ *Runtime, f *Value) { _, _ = f.CallContext(exits{t.Context()}) }, true},
		{"a close", func(r *Runtime, _ *Value) { r.OnClose(func() {}); r.Close() }, false},
		{"a hook of a close", func(r *Runtime, _ *Value) { r.OnClose(runtime.Goexit); r.Close() }, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			r := New()
			defer r.Close()
			f, err := r.Eval(`(function () {})`)
			if err != nil {
				t.Fatal(err)
			}
			rt, returned, done := r.rt, false, make(chan struct{})
			go func() {
				defer close(done)
				c.call(r, &f)
				returned = true
			}()
			<-done
			if returned == c.exits {
				t.Errorf("the call returned: %v, want %v", returned, !c.exits)
			}
			if noted := rt.HostRuns(); noted != c.exits {
				t.Errorf("code of the host's that never returned is noted: %v, want %v", noted, c.exits)
			}
		})
	}
}

// TestUsesEndWhereTheyBegin: whoever begins a use of a runtime ends it itself, by an EndUse
// that is deferred, by itself, or by a plain EndUseNow. In a deferred function of its own an
// EndUse is told of no panic that goes through the use, and called plainly it asks in vain. A
// deferred EndUseNow ends the use in a panic too, and asks nothing. Between a UseDone and the
// EndUse it speaks to nothing is called, which could panic or end a use of its own.
func TestUsesEndWhereTheyBegin(t *testing.T) {
	t.Parallel()
	uses := 0
	fset := token.NewFileSet()
	// in looks through a function's own statements, and through each function in it by itself.
	var in func(body ast.Node)
	in = func(body ast.Node) {
		begins, defers := false, false
		var ends, dones []token.Pos
		last := map[ast.Node]bool{} // the calls after which the function only returns
		deferred := map[*ast.CallExpr]bool{}
		ast.Inspect(body, func(n ast.Node) bool {
			if f, ok := n.(*ast.FuncLit); ok {
				in(f.Body)
				return false
			}
			if d, ok := n.(*ast.DeferStmt); ok {
				deferred[d.Call] = true // which is looked at next
			}
			if b, ok := n.(*ast.BlockStmt); ok {
				for i, s := range b.List {
					if e, ok := s.(*ast.ExprStmt); ok {
						last[e.X] = returnsNext(b.List[i+1:], n == body)
					}
				}
			}
			if c, ok := n.(*ast.CallExpr); ok {
				if s, ok := c.Fun.(*ast.SelectorExpr); ok {
					switch s.Sel.Name {
					case "BeginUse", "BeginClose":
						begins = true
						uses++
					case "UseDone":
						dones = append(dones, c.Pos())
						if !last[c] {
							t.Errorf("%s: UseDone is not the last thing before a return of what is there", fset.Position(c.Pos()))
						}
					case "EndUse", "EndUseNow":
						ends = append(ends, c.Pos())
						defers = defers || deferred[c]
						if want := s.Sel.Name == "EndUse"; deferred[c] != want {
							t.Errorf("%s: %s is deferred: %v, want %v", fset.Position(c.Pos()), s.Sel.Name, !want, want)
						}
					}
				}
			}
			return true
		})
		if !defers || len(deferred) > 1 {
			for _, at := range dones {
				t.Errorf("%s: UseDone in a function that does not defer an EndUse alone", fset.Position(at))
			}
		}
		if !begins {
			for _, at := range ends {
				t.Errorf("%s: EndUse in a function that begins no use", fset.Position(at))
			}
		} else if len(ends) == 0 {
			t.Errorf("%s: a use begins in a function that ends none", fset.Position(body.Pos()))
		}
	}
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && path != "." && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata"):
			return fs.SkipDir
		case d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go"):
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			if ok, _ := build.Default.MatchFile(filepath.Dir(path), d.Name()); !ok {
				return nil // a newer Go's (buffers_go127.go), and looked at with that one
			}
			return err
		}
		for _, d := range f.Decls {
			// cutUse ends what the EndUse that called it did.
			if fn, ok := d.(*ast.FuncDecl); ok && fn.Body != nil && fn.Name.Name != "cutUse" {
				in(fn.Body)
			} else if g, ok := d.(*ast.GenDecl); ok {
				in(g)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if uses < 40 {
		t.Errorf("%d uses found, too few for a look at all", uses)
	}
}

// returnsNext reports whether a function does nothing more, with rest to run, but return what
// it has: names and constants. Past the end of a block that is not its body it might.
func returnsNext(rest []ast.Stmt, body bool) bool {
	if len(rest) == 0 {
		return body
	}
	ret, ok := rest[0].(*ast.ReturnStmt)
	if !ok {
		return false
	}
	for _, v := range ret.Results {
		switch v.(type) {
		case *ast.Ident, *ast.BasicLit:
		default:
			return false
		}
	}
	return true
}
