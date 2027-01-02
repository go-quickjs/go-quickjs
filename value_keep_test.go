package quickjs_test

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// valueReadsHeld are the functions that read what a Value names and give it to their
// callers, which have the runtime, or do as TestReadsOfValuesKeepThem asks.
var valueReadsHeld = map[string]string{
	"encodeOwn":     "for a caller that has the runtime: the Value it converts is in memory the caller has",
	"vmValue":       "for a caller that has the runtime",
	"thrownGoError": "for a caller that has the runtime: what a Go function returned to a script",
	"init":          "hostaccess.Unwrap, which only tests may call (internal/cmd/rootcheck)",
}

// valueWords are the methods of a vm.Value that read its own bits and no heap.
var valueWords = []string{"Kind", "Number", "BoolValue", "NeedsHostRoot", "HeapValue", "ShortBigInt"}

// TestReadsOfValuesKeepThem holds each function of the package that reads what a Value
// names (its field v) to keeping the Value's root until it has the runtime, or, where
// it takes that not at all, until its last read (Value.keep). A collection on another
// goroutine may else find the object dead under it: a window of some instructions, that
// no run finds.
func TestReadsOfValuesKeepThem(t *testing.T) {
	t.Parallel()
	fset, seen := token.NewFileSet(), map[string]bool{}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		// An older Go does not read a file that only a newer one builds.
		if ok, err := build.Default.MatchFile(".", name); err != nil {
			t.Fatal(err)
		} else if !ok {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			last, kept, held := map[string]token.Pos{}, map[string]token.Pos{}, token.NoPos
			keeps := func(x ast.Expr, at token.Pos) {
				s := types.ExprString(x)
				kept[s] = max(kept[s], at)
			}
			word := map[*ast.SelectorExpr]bool{}
			var later int // within a defer, which runs at the function's end
			var walk func(n ast.Node) bool
			walk = func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.DeferStmt:
					later++
					ast.Inspect(n.Call, walk)
					later--
					return false
				case *ast.CallExpr:
					at := n.End()
					if later != 0 {
						at = fn.End()
					}
					if sel, ok := n.Fun.(*ast.SelectorExpr); ok {
						switch m := sel.Sel.Name; {
						case m == "BeginUse" || m == "EnterEntry" || m == "EnterFound":
							held = max(held, n.Pos())
						case m == "enterHost":
							held = max(held, n.Pos())
							keeps(sel.X, at)
						case m == "keep" || m == "closed" || m == "checkIncoming":
							keeps(sel.X, at)
						case m == "KeepAlive" && len(n.Args) == 1:
							keeps(n.Args[0], at)
						case strings.HasPrefix(m, "Is") || slices.Contains(valueWords, m):
							if v, ok := sel.X.(*ast.SelectorExpr); ok && v.Sel.Name == "v" {
								word[v] = true
							}
						}
					}
				case *ast.SelectorExpr:
					if n.Sel.Name == "v" && !word[n] {
						s := types.ExprString(n.X)
						last[s] = max(last[s], n.End())
						reads++
					}
				}
				return true
			}
			ast.Inspect(fn.Body, walk)
			for _, x := range slices.Sorted(maps.Keys(last)) {
				need := last[x]
				if held != token.NoPos {
					need = held
				}
				if kept[x] >= need && kept[x] != token.NoPos {
					continue
				}
				if valueReadsHeld[fn.Name.Name] != "" {
					seen[fn.Name.Name] = true
					continue
				}
				t.Errorf("%s: %s reads %s.v and does not keep %[3]s's root until it has the runtime, or is done: call %[3]s.keep() after that", fset.Position(last[x]), fn.Name.Name, x)
			}
		}
	}
	if reads < 40 {
		t.Errorf("%d reads of Values were found: the test looks at nothing", reads)
	}
	for name := range valueReadsHeld {
		if !seen[name] {
			t.Errorf("valueReadsHeld lists %s, which needs it no longer", name)
		}
	}
}

// hostaccess.Pinned keeps what it gives though the Value is gone, until the scope is
// closed, and gives nothing while nobody has the runtime.
func TestPinnedValue(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	r := hostaccess.VM(rt)
	made := func(src string) quickjs.Value {
		v, err := rt.Eval(src)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	v := made(`({ s: "text " + 1 })`)
	func() {
		defer func() {
			if p := recover(); p != "hostaccess.Pinned: nobody has the value's runtime" {
				t.Errorf("with nobody in the runtime: panic %v", p)
			}
		}()
		hostaccess.Pinned(v)
	}()
	r.BeginUse()
	r.Heap().SetChecks(heap.Checks{Poison: true})
	sc := r.OpenHeld()
	held := hostaccess.Pinned(v)
	v.Release()
	if got := hostaccess.Pinned(v); !got.IsUndefined() {
		t.Error("a released Value is not undefined")
	}
	r.Heap().CollectMajor()
	s, err := r.GetProp(held, r.Intern("s"))
	if err != nil || !s.IsString() || r.StrCopyGo(s.String()) != "text 1" {
		t.Errorf("after a collection: %v, %v", s, err)
	}
	r.CloseHeld(sc)
	r.EndUse()
}

// Values are dropped right after the one call each is made for, while Go's collector
// runs all the time and the runtime is collected without a pause on other goroutines.
// What dies is overwritten, so that a method that reads what is dead gives a wrong
// answer.
func TestDroppedValuesBesideACollection(t *testing.T) {
	// Serial: forces collections.
	rt := quickjs.New()
	defer rt.Close()
	r := hostaccess.VM(rt)
	r.BeginUse()
	r.Heap().SetChecks(heap.Checks{Poison: true})
	r.EndUse()
	collectedAllTheWhile(rt)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				runtime.GC()
			}
		}
	}()
	defer func() { close(stop); <-done }()
	if _, err := rt.Eval(`function make(i) { return { s: "text " + i, a: [i, i + 1], f() { return i }, big: 10n ** 30n + BigInt(i) } }`); err != nil {
		t.Fatal(err)
	}
	value := func(v quickjs.Value, err error) quickjs.Value {
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	get := func(i int, name string) quickjs.Value {
		return value(value(rt.Eval(fmt.Sprintf("make(%d)", i))).Get(name))
	}
	n := 0
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); n++ {
		text := fmt.Sprint("text ", n)
		if s := get(n, "s").String(); s != text {
			t.Fatalf("%d: a string is %q", n, s)
		}
		if k := get(n, "a").Kind(); k != quickjs.KindArray {
			t.Fatalf("%d: an array's kind is %v", n, k)
		}
		if k := get(n, "f").Kind(); k != quickjs.KindFunction || !get(n, "f").IsFunction() || !get(n, "a").IsArray() || !get(n, "a").Bool() {
			t.Fatalf("%d: a function's kind is %v", n, k)
		}
		if v := value(get(n, "f").Call()); v.Int() != n {
			t.Fatalf("%d: a function gives %v", n, v)
		}
		if v := value(value(rt.Eval("(f, a) => f.call(null) + a[1]")).Call(get(n, "f"), get(n, "a"))); v.Int() != 2*n+1 {
			t.Fatalf("%d: a function of two arguments gives %v", n, v)
		}
		if s, want := get(n, "big").String(), fmt.Sprintf("1000000000000000000000%09d", n); s != want {
			t.Fatalf("%d: a BigInt is %s, want %s", n, s, want)
		}
		if !get(n, "s").StrictEqual(get(n, "s")) || !get(n, "big").StrictEqual(get(n, "big")) {
			t.Fatalf("%d: equal values are not", n)
		}
		if eq, err := get(n, "s").Equal(get(n, "s")); err != nil || !eq {
			t.Fatalf("%d: equal values are not, %v", n, err)
		}
	}
	t.Logf("%d rounds", n)
	if n < 10 {
		t.Errorf("%d rounds: the test tests little", n)
	}
}
