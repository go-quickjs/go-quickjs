package apitest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestHostCode finds every place in a small source where a host can hand
// over code, each way a place can be written on its own.
func TestHostCode(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, src string
		want      map[string]string
	}{
		{"two parameters of a call", `func F(a func(), n int, b error) {}`,
			map[string]string{"F(a)": "func()", "F(b)": "error"}},
		{"two parameters of one type", `func F(a, b any) {}`, map[string]string{"F(a)": "any", "F(b)": "any"}},
		{"a parameter with no name", `func F(func()) {}`, map[string]string{"F(_)": "func()"}},
		{"a method, and one of an unexported type", "type T struct{}\nfunc (t *T) M(f ...func()) {}\ntype u struct{}\nfunc (u) M(f func()) {}",
			map[string]string{"T.M(f)": "...func()"}},
		{"an embedded foreign type", `type T struct{ io.Reader; N int }`, map[string]string{"T.Reader": "io.Reader"}},
		{"an embedded pointer to one", `type T struct{ *http.Client }`, map[string]string{"T.Client": "*http.Client"}},
		{"an embedded interface", "type I interface{ M() }\ntype T struct{ I }", map[string]string{"T.I": "I"}},
		{"an embedded function", "type F func()\ntype T struct{ F }", map[string]string{"T.F": "F"}},
		{"an embedded struct's fields", "type in struct{ Hook, hook func() }\ntype T struct{ in }",
			map[string]string{"T.Hook": "func()"}},
		{"an embedded plain type", `type T struct{ time.Time }`, map[string]string{}},
		{"a sequence", `func F(s iter.Seq[int]) {}`, map[string]string{"F(s)": "iter.Seq[int]"}},
		{"a struct with no name", `func F(o struct{ Hook func() }) {}`, map[string]string{"F(o)": "struct{Hook func()}"}},
		{"a variable", "var Hook func()\nvar hook func()\nvar N int", map[string]string{"Hook": "func()"}},
		{"a list, a map and a channel", `func F(l []func(), m map[string]error, c chan any) {}`,
			map[string]string{"F(l)": "[]func()", "F(m)": "map[string]error", "F(c)": "chan any"}},
		{"what the host cannot write", "type config struct{ hook func() }\ntype Option func(*config)\nfunc New(opts ...Option) {}",
			map[string]string{}},
		{"a struct of the package's, its field apart", "type O struct{ Hook func(); hook func() }\nfunc F(o *O) {}",
			map[string]string{"O.Hook": "func()"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f, err := parser.ParseFile(token.NewFileSet(), "p.go", "package p\n"+c.src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			if got := hostCode([]*ast.File{f}, []string{"time.Time"}); !maps.Equal(got, c.want) {
				t.Errorf("got %v; want %v", got, c.want)
			}
		})
	}
}

// TestFilesOfANewerGo leaves out the files only a newer Go builds, whatever
// their language, reads those of every other platform and tag, and refuses
// one it cannot parse.
func TestFilesOfANewerGo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, src string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o666); err != nil {
			t.Fatal(err)
		}
	}
	for name, constraint := range map[string]string{
		"Newer": "go1.9999", "NewerTagged": "sometag && go1.9999", "NewerNot": "!(windows || !go1.9999)",
	} {
		write(name+".go", "//go:build "+constraint+"\n\npackage p\n\nfunc "+name+"[ words of a later language\n")
	}
	want := []string{"Always", "Old", "Older", "Other", "Tagged"}
	for name, constraint := range map[string]string{
		"Old": "go1.21", "Older": "!go1.9999", "Other": "plan9 || go1.9999", "Tagged": "sometag && !linux",
	} {
		write(name+".go", "// Text.\n\n//go:build "+constraint+"\n\npackage p\n\nfunc "+name+"() {}\n")
	}
	write("Always.go", "package p\n\n//go:build go1.9999\nfunc Always() {}\n")
	write("p_test.go", "package p\n\nfunc Tested() {}\n")
	got := Calls(t, dir)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("got %v; want %v", got, want)
	}
	write("broken.go", "package p\n\nfunc Broken[ words\n")
	if _, err := parseFiles(dir); err == nil {
		t.Error("a file no constraint leaves out does not parse, and nothing said so")
	}
}
