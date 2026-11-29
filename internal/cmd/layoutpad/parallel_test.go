package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// The configurations' outputs are written in their order whatever order
// their solves end in: the last ends first here.
func TestForEachConfigOrder(t *testing.T) {
	cs := make([]*config, 6)
	for i := range cs {
		cs[i] = &config{goos: "windows", goarch: "amd64", jit: i%2 == 1, wasm: i/2%2 == 1}
	}
	for _, jobs := range []int{1, 3, len(cs)} {
		var w bytes.Buffer
		var running, most atomic.Int32
		err := forEachConfig(&w, cs, jobs, func(c *config, out io.Writer) error {
			n := running.Add(1)
			for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
			}
			defer running.Add(-1)
			for i, d := range cs {
				if d == c {
					time.Sleep(time.Duration(len(cs)-i) * 5 * time.Millisecond)
				}
			}
			fmt.Fprintf(out, "%s: one\n", c)
			fmt.Fprintf(out, "%s: two\n", c)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		var want bytes.Buffer
		for _, c := range cs {
			fmt.Fprintf(&want, "%s: one\n%s: two\n", c, c)
		}
		if w.String() != want.String() {
			t.Errorf("-j %d wrote\n%s\nwant\n%s", jobs, w.String(), want.String())
		}
		if got := int(most.Load()); got > jobs {
			t.Errorf("-j %d ran %d at once", jobs, got)
		}
	}
}

// A configuration that fails returns its error once those before it are
// written, with its own output, and no configuration after it starts that
// had not started.
func TestForEachConfigError(t *testing.T) {
	cs := make([]*config, 5)
	for i := range cs {
		cs[i] = &config{goos: "linux", goarch: "amd64", jit: i%2 == 1, wasm: i > 1}
	}
	var w bytes.Buffer
	var started atomic.Int32
	bad := errors.New("no settle")
	err := forEachConfig(&w, cs, 1, func(c *config, out io.Writer) error {
		started.Add(1)
		fmt.Fprintf(out, "%s\n", c)
		if c == cs[2] {
			return bad
		}
		return nil
	})
	if err != bad {
		t.Fatalf("error %v", err)
	}
	if want := fmt.Sprintf("%s\n%s\n%s\n", cs[0], cs[1], cs[2]); w.String() != want {
		t.Errorf("wrote\n%s\nwant\n%s", w.String(), want)
	}
	if n := started.Load(); n != 3 {
		t.Errorf("%d configurations started, want 3", n)
	}
}

// A file replaced is written whole, and nothing is left beside it.
func TestReplaceFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "layoutpad_linux_amd64.go")
	for _, src := range []string{"package vm\n", "package vm\n\nconst x = 1\n"} {
		if err := replaceFile(path, []byte(src)); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(path); err != nil || string(b) != src {
			t.Fatalf("read %q, %v; want %q", b, err, src)
		}
	}
	if es, _ := os.ReadDir(dir); len(es) != 1 {
		t.Fatalf("%d files in the directory, want 1", len(es))
	}
}
