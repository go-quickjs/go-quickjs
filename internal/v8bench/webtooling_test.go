package v8bench

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// The fixed mode keeps cli.js's suite rather than run it: the one line
// that runs it is replaced, and a cli.js with none, or more than one,
// fails.
func TestWebtoolingFixed(t *testing.T) {
	t.Parallel()
	got, err := webtoolingFixed("const suite = f();\nsuite.run();\n// suite.run();\n")
	if err != nil {
		t.Fatal(err)
	}
	if want := "const suite = f();\nglobalThis.__webtoolingSuite = suite;\n// suite.run();\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	for _, src := range []string{"suite.run();", "x\nsuite.run();\ny\nsuite.run();\n"} {
		if _, err := webtoolingFixed(src); err == nil {
			t.Errorf("%q: no error", src)
		}
	}
}

// cli.js is read only if it has the pinned SHA-256, as a fetched file of
// the other suites is.
func TestWebtoolingPin(t *testing.T) {
	t.Parallel()
	s := suiteNamed("webtooling")
	if p := s.pins["cli.js"]; p.sha256 != webtooling.sum {
		t.Fatalf("cli.js's pin %q, want %q", p.sha256, webtooling.sum)
	}
	err := checkPin(s, "cli.js", []byte("not the bundle"))
	if err == nil || !strings.Contains(err.Error(), "want "+webtooling.sum) {
		t.Fatalf("other bytes: %v", err)
	}
	for key, a := range webtooling.archives {
		if len(a.sha256) != 64 || !strings.Contains(a.url, webtooling.node) {
			t.Errorf("%s: Node's archive %q, SHA-256 %q", key, a.url, a.sha256)
		}
	}
}

// unpack extracts zip and gzipped tar archives without their top
// directory, and writes nothing out of it.
func TestWebtoolingUnpack(t *testing.T) {
	t.Parallel()
	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	for name, body := range map[string]string{"top/a.txt": "a", "top/d/b.txt": "b"} {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(body))
	}
	zw.Close()
	var tb bytes.Buffer
	gz := gzip.NewWriter(&tb)
	tw := tar.NewWriter(gz)
	for name, body := range map[string]string{"top/a.txt": "a", "top/d/b.txt": "b"} {
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	archives := map[string][]byte{"x.tar.gz": tb.Bytes()}
	if runtime.GOOS != "linux" {
		// Linux's tar, GNU's, reads no zip archive; Node's for Linux are
		// gzipped tar archives.
		archives["x.zip"] = zb.Bytes()
	}
	for name, b := range archives {
		dir := filepath.Join(t.TempDir(), "out")
		if err := unpack(b, name, dir); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for f, want := range map[string]string{"a.txt": "a", "d/b.txt": "b"} {
			got, err := os.ReadFile(filepath.Join(dir, f))
			if err != nil || string(got) != want {
				t.Errorf("%s: %s is %q (%v), want %q", name, f, got, err, want)
			}
		}
	}
	var eb bytes.Buffer
	gz = gzip.NewWriter(&eb)
	tw = tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "top/../../escape.txt", Mode: 0o644, Size: 1, Typeflag: tar.TypeReg})
	tw.Write([]byte("x"))
	tw.Close()
	gz.Close()
	root := t.TempDir()
	unpack(eb.Bytes(), "e.tar.gz", filepath.Join(root, "a", "out"))
	for _, p := range []string{filepath.Join(root, "escape.txt"), filepath.Join(root, "a", "escape.txt")} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("a path out of the archive's directory unpacked to %s", p)
		}
	}
}

// webtoolingShapesOver bounds the shapes the tree holds after each Web
// Tooling tool past its layouts by prototype and named keys
// (vm.ShapeModel): a quarter more at most. It holds 1.10 to 1.16 times
// them; a layout for each index key of an ordinary object and a chain for
// each copy of a literal had taken it to 1.7 and past.
const webtoolingShapesOver = 4

// webtoolingLayouts bounds the layouts that live after any of the Web Tooling
// tools, all run in one runtime (vm.ShapeStats' Live): what the most of them
// hold is their own programs'.
const webtoolingLayouts = 1 << 15

// The suite runs to its end, every benchmark once, without and with the
// JIT, in a directory internal/cmd/v8bench/webtooling built cli.js into,
// and in one runtime, as the fixed mode runs it: the shapes the tree holds are
// close to the layouts that differ by prototype and named keys
// (webtoolingShapesOver), and those that live do not grow from tool to tool
// (webtoolingLayouts).
func TestWebtoolingRuns(t *testing.T) {
	t.Parallel()
	dir := os.Getenv("V8BENCH_WEBTOOLING_DIR")
	if dir == "" {
		t.Skip("set V8BENCH_WEBTOOLING_DIR to a directory internal/cmd/v8bench/webtooling built cli.js into")
	}
	b, err := os.ReadFile(filepath.Join(dir, "cli.js"))
	if err != nil {
		t.Fatal(err)
	}
	if err := checkPin(suiteNamed("webtooling"), "cli.js", b); err != nil {
		t.Fatal(err)
	}
	fixed, err := webtoolingFixed(string(b))
	if err != nil {
		t.Fatal(err)
	}
	for _, opts := range [][]quickjs.Option{nil, {quickjs.WithJIT()}} {
		rt := quickjs.New(opts...)
		// Closed, so that a compile that crashed fails the test
		// (hostaccess.Closing).
		defer rt.Close()
		if _, err := rt.Eval(`globalThis.print = function () {}; globalThis.now = () => Date.now();` + webtoolingQuiet); err != nil {
			t.Fatal(err)
		}
		if _, err := rt.EvalFile("cli.js", fixed); err != nil {
			t.Fatalf("cli.js: %v", err)
		}
		names, err := rt.Eval(webtoolingNames)
		if err != nil {
			t.Fatal(err)
		}
		list := strings.Split(names.String(), ",")
		if len(list) != 18 {
			t.Errorf("%d benchmarks, want 18: %v", len(list), list)
		}
		for _, name := range list {
			if _, err := rt.Eval(webtoolingScript(name, 1, true)); err != nil {
				t.Errorf("%s (options %d): %v", name, len(opts), err)
			}
			if st := hostaccess.VM(rt).LiveShapes(); st.Live > webtoolingLayouts {
				t.Errorf("%s (options %d): %d layouts live, want %d at most (%v)", name, len(opts), st.Live, webtoolingLayouts, st)
			}
			held, layouts := hostaccess.VM(rt).ShapeModel()
			t.Logf("%s (options %d): the tree holds %d shapes of %d layouts by prototype and named keys", name, len(opts), held, layouts)
			if held > layouts+layouts/webtoolingShapesOver {
				t.Errorf("%s (options %d): the tree holds %d shapes of %d layouts, more than a %dth more", name, len(opts), held, layouts, webtoolingShapesOver)
			}
		}
		rt.Close()
	}
}

// -want fails a run whose tool answered otherwise than the reference did:
// every run's result hash is checked against the reference's first, and a
// tool the reference has no line for fails as well.
func TestWebtoolingCheckHashes(t *testing.T) {
	t.Parallel()
	want := webtoolingParseHashes("acorn 1a2b/10 1a2b/10\nbabel 9f9f/400 8e8e/410 7d7d/420\n")
	if err := webtoolingCheckHashes("acorn", []string{"1a2b/10", "1a2b/10"}, want); err != nil {
		t.Errorf("the same results: %v", err)
	}
	// babel's answer is another at each run.
	for n := 1; n <= 3; n++ {
		if err := webtoolingCheckHashes("babel", []string{"9f9f/400", "8e8e/410", "7d7d/420"}[:n], want); err != nil {
			t.Errorf("the same results, run by run, of %d runs: %v", n, err)
		}
	}
	err := webtoolingCheckHashes("babel", []string{"9f9f/400", "9f9f/400"}, want)
	if err == nil || err.Error() != "babel: run 2's result hash 9f9f/400, the reference's 8e8e/410" {
		t.Errorf("a result of another run's: %v", err)
	}
	err = webtoolingCheckHashes("acorn", []string{"1a2b/10", "1a2b/10", "1a2b/10"}, want)
	if err == nil || err.Error() != "acorn: -want's file holds 2 of this process's 3 runs: make it with -hashes and -n 3" {
		t.Errorf("more runs than the reference's: %v", err)
	}
	if err := webtoolingCheckHashes("prepack", []string{"1/1"}, want); err == nil {
		t.Error("a tool with no reference: no error")
	}
	if err := webtoolingCheckHashes("prepack", []string{"1/1"}, nil); err != nil {
		t.Errorf("no reference: %v", err)
	}
}

// The result hash tells answers apart by their values and their shape,
// cycles included, and gives the same answer the same hash.
func TestWebtoolingResultHash(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	if _, err := rt.Eval(webtoolingHashJS); err != nil {
		t.Fatal(err)
	}
	v, err := rt.Eval(`(() => {
		const a = {x: 1, y: [1, "2", null]}, b = {x: 1, y: [1, "2", null]}, c = {x: 1, y: [1, 2, null]};
		const d = {k: 1}; d.self = d;
		const e = {k: 1}; e.self = e;
		return [__wtHash(a) === __wtHash(b), __wtHash(a) !== __wtHash(c), __wtHash(d) === __wtHash(e),
			__wtHash({p: 1, q: 2}) !== __wtHash({q: 2, p: 1}), __wtHash(undefined) !== __wtHash(null)].join()
	})()`)
	if err != nil {
		t.Fatal(err)
	}
	if got := v.String(); got != "true,true,true,true,true" {
		t.Errorf("hashes: %s", got)
	}
}
