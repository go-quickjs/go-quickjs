package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// endsHeld is a package whose Runtime.over has a slice of references over a collection, by the
// names package vm's rules have, and calls what nobody knows.
const endsHeld = `package held

type Value uint64

type Runtime struct{ stack []Value }

//go:noinline
func (r *Runtime) safepointGC() {}

//go:noinline
func (r *Runtime) all() []Value { return append([]Value(nil), r.stack...) }

//go:noinline
func use(vs ...Value) {}

func (r *Runtime) over() {
	vs := r.all()
	r.safepointGC()
	use(vs...)
}
`

// endsInOrder is such a package with nothing held, and with a call of which nobody knows what
// it calls.
const endsInOrder = `package held

type Value uint64

type Runtime struct{ done func() }

//go:noinline
func (r *Runtime) safepointGC() {}

func (r *Runtime) over() {
	r.done()
	r.safepointGC()
}
`

// TestEndsWithOne holds what rootcheck ends with: 1 where it prints a finding, 0 where it
// prints none or -list asks for the list alone, whatever is beside the findings, and 2
// where it did not look at what it was asked about.
func TestEndsWithOne(t *testing.T) {
	t.Parallel()
	pack := func(text string) string {
		dir := t.TempDir()
		for name, text := range map[string]string{"go.mod": "module held\n\ngo 1.25\n", "held.go": text} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o666); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	args, sample := filepath.Join("testdata", "args"), filepath.Join("testdata", "sample")
	bad, good := pack(endsHeld), pack(endsInOrder)
	for _, c := range []struct {
		name string
		args []string
		code int
		out  string // in what it prints
		errs string // and in what it says beside that
	}{
		{"a finding", []string{"-dir", bad}, 1, "vs", "rootcheck: 1 findings"},
		{"its list alone", []string{"-dir", bad, "-list"}, 0, "vs", ""},
		{"none", []string{"-dir", good}, 0, "", "1 of 2 calls of which it is not known what they call"},
		{"a listing", []string{"-dir", good, "-lost"}, 0, "r.done", ""},
		{"a way", []string{"-dir", good, "-why", "Runtime.over"}, 0, "Runtime.over > the host's r.done", ""},
		{"another list's finding", []string{"-args", "-dir", args}, 1, "sample.go", "findings"},
		{"another list alone", []string{"-args", "-list", "-dir", args}, 0, "sample.go", ""},
		{"a count beside no finding", []string{"-args", "-dir", sample}, 0, "of 0 built-ins", ""},
		{"no such function", []string{"-dir", good, "-why", "Runtime.ovre"}, 2, "", `no function is called "Runtime.ovre"`},
		{"two lists", []string{"-dir", good, "-args", "-views"}, 2, "", "one of args, views at a time"},
		{"of the packages around, and none named", []string{"-dir", good, "-above"}, 2, "", "name them with -outside"},
		{"no package", []string{"-dir", filepath.Join(good, "none")}, 2, "", "rootcheck:"},
		{"no such flag", []string{"-abvoe"}, 2, "", "-abvoe"},
		{"a word too many", []string{"-dir", good, "views"}, 2, "", "what is views to be?"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			var out, errs strings.Builder
			if code := run(c.args, &out, &errs); code != c.code {
				t.Errorf("it ends with %d, want %d", code, c.code)
			}
			if c.out == "" && out.Len() != 0 || !strings.Contains(out.String(), c.out) {
				t.Errorf("it prints %q, want %q in it", &out, c.out)
			}
			if !strings.Contains(errs.String(), c.errs) {
				t.Errorf("it says %q, want %q in it", &errs, c.errs)
			}
		})
	}
}
