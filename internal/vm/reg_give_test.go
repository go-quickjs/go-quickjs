package vm

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// frameMakers are the functions that write a frame's function (its cl or
// callee) where the frame is being made, not given to another function's
// code -- a frame no loop has a state of yet -- each with why.
var frameMakers = map[string]string{
	"nativeMakeCall":      "makes the Go frame of a call the native code entered, from its record (nativeMake)",
	"jitMakeNativeFrame":  "makes the frame of a built-in a call of Go put off (jitLazyNative)",
	"jitRegGenFill":       "fills the frame being made of a generator's level (jitRegPushLevel)",
	"jitDerivedFrame":     "fills the frame being made of a derived constructor's level (jitRegPushLevel)",
	"clearReturnedFrames": "clears frames past the depth, which run nothing",
}

// frameGivesOutside lists, in the Go source src of file name, each write
// of a made frame's function -- an assignment to its cl or callee -- made
// outside regGive and the frame makers (frameMakers): a frame named by a
// parameter or variable of type *frame, or got from frameAt, a
// conversion to *frame or a field f, that was not pushed in the same
// function (pushFrame, the frame block's cur, the JIT's stand-ins).
func frameGivesOutside(t *testing.T, fset *token.FileSet, file *ast.File) []string {
	var bad []string
	for _, d := range file.Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Body == nil || fd.Name.Name == "regGive" || frameMakers[fd.Name.Name] != "" {
			continue
		}
		isFrameType := func(e ast.Expr) bool {
			if s, ok := e.(*ast.StarExpr); ok {
				e = s.X
			}
			id, ok := e.(*ast.Ident)
			return ok && id.Name == "frame"
		}
		frames, fresh := map[string]bool{}, map[string]bool{}
		for _, l := range []*ast.FieldList{fd.Recv, fd.Type.Params} {
			if l == nil {
				continue
			}
			for _, p := range l.List {
				if isFrameType(p.Type) {
					for _, n := range p.Names {
						frames[n.Name] = true
					}
				}
			}
		}
		// What a variable is set to: a frame made here, or one made before.
		classify := func(name string, rhs ast.Expr) {
			switch x := rhs.(type) {
			case *ast.UnaryExpr:
				if ix, ok := x.X.(*ast.IndexExpr); ok {
					if s, ok := ix.X.(*ast.SelectorExpr); ok && s.Sel.Name == "cur" {
						fresh[name] = true
						return
					}
				}
				if s, ok := x.X.(*ast.SelectorExpr); ok && s.Sel.Name == "calleeFrame" {
					fresh[name] = true
				}
			case *ast.CallExpr:
				if s, ok := x.Fun.(*ast.SelectorExpr); ok {
					switch s.Sel.Name {
					case "pushFrame", "standIn":
						fresh[name] = true
					case "frameAt", "topFrame":
						frames[name] = true
					}
				}
				if p, ok := x.Fun.(*ast.ParenExpr); ok && isFrameType(p.X) {
					frames[name] = true
				}
			case *ast.SelectorExpr:
				if x.Sel.Name == "f" {
					frames[name] = true
				}
			}
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			switch s := n.(type) {
			case *ast.ValueSpec:
				for _, nm := range s.Names {
					if s.Type != nil && isFrameType(s.Type) {
						frames[nm.Name] = true
					}
				}
			case *ast.AssignStmt:
				if len(s.Lhs) == len(s.Rhs) {
					for i, l := range s.Lhs {
						if id, ok := l.(*ast.Ident); ok {
							classify(id.Name, s.Rhs[i])
						}
					}
				}
				for _, l := range s.Lhs {
					sel, ok := l.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "cl" && sel.Sel.Name != "callee" {
						continue
					}
					id, ok := sel.X.(*ast.Ident)
					if !ok || !frames[id.Name] || fresh[id.Name] {
						continue
					}
					bad = append(bad, fset.Position(l.Pos()).String()+" in "+fd.Name.Name+": "+id.Name+"."+sel.Sel.Name)
				}
			}
			return true
		})
	}
	return bad
}

// TestFrameGivesGoThroughRegGive holds the package to giving a made
// frame to another function's code through regGive alone, which makes
// the state a loop keeps of the frame the callee's with it: a write of a
// frame's cl or callee elsewhere is a frame being made (frameMakers, or a
// frame pushed in the same function). A give that wrote the frame alone
// had left a native loop's state naming the giver's code -- its end
// closing captures by that code's rule, a stack walk reading its closure.
func TestFrameGivesGoThroughRegGive(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range frameGivesOutside(t, fset, f) {
			t.Errorf("a frame's function written outside regGive: %s", b)
		}
	}
	// The check itself finds what it is for, and passes what it is not.
	const src = `package vm
func (r *Runtime) give(f *frame, cl *closure) { f.cl = cl }
func (r *Runtime) take(n *nativeCtx, cl *closure) { f := (*frame)(nativePtr(&n.nf)); f.cl, f.pc = cl, 0 }
func (r *Runtime) walk(cl *closure, o *Object) { f := r.frameAt(3); f.callee = o }
func (r *Runtime) run(run *jitRegRun, cl *closure) { f := run.f; f.cl = cl }
func (r *Runtime) push(cl *closure, o *Object) { f := r.pushFrame(); f.cl, f.callee = cl, o }
func (r *Runtime) enter(cl *closure) { off := 0; f := &r.cur[off]; f.cl = cl }
func (r *Runtime) other(e *regCallCache, cl *closure) { e.cl = cl }
func (r *Runtime) regGive(f *frame, cl *closure) { f.cl = cl }`
	f, err := parser.ParseFile(fset, "bad.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := frameGivesOutside(t, fset, f); len(got) != 4 {
		t.Fatalf("the check found %d of the four gives: %q", len(got), got)
	}
}
