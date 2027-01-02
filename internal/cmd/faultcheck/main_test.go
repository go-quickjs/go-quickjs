package main

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// fakeEnv has the test's own program be a go test -json: it prints the
// variable's lines but the last, which is the code it exits with.
const fakeEnv = "FAULTCHECK_FAKE_GO_TEST"

func TestMain(m *testing.M) {
	if lines := strings.Split(os.Getenv(fakeEnv), "\n"); len(lines) > 1 {
		for _, l := range lines[:len(lines)-1] {
			os.Stdout.WriteString(l + "\n")
		}
		code := 0
		for _, c := range lines[len(lines)-1] {
			code = code*10 + int(c-'0')
		}
		os.Exit(code)
	}
	os.Exit(m.Run())
}

// What a run comes to where go test does not say all: each is planted as the
// output and the exit code of one.
func TestRunThatSaysNothingFails(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const (
		pass = `{"Action":"pass","Package":"p"}` + "\n"
		skip = `{"Action":"skip","Package":"none"}` + "\n"
		fail = `{"Action":"fail","Package":"q","Test":"TestC"}` + "\n" + `{"Action":"fail","Package":"q"}` + "\n"
	)
	for _, tt := range []struct {
		name, out string
		err       string // the run's error, or "" for none
		code      int    // print's then
		says      string
	}{
		{"all passed", pass + "0", "", 0, "ok: no recovered hardware fault in 1 packages"},
		{"one failed, one passed", pass + fail + "1", "", 0, "tests failed (not counted here): -|q"},
		{"every package failed", fail + "1", "", 2, "FAIL: no package passed with the tags -"},
		{"no package has tests", skip + "0", "", 2, "FAIL: no package passed with the tags -"},
		{"stopped after a package", pass + "1", "not for a package it reported", 0, ""},
		{"ended by another code", pass + fail + "3", "exit status 3", 0, ""},
		{"nothing printed", "\n0", "reported nothing", 0, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command(self)
			cmd.Env = append(os.Environ(), fakeEnv+"="+tt.out)
			r := newReport()
			err := r.run("-", cmd, io.Discard)
			if !slices.Contains(cmd.Env, skipFaults) {
				t.Error("its tests that fault on purpose do not skip")
			}
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("error %v, want one of %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var w bytes.Buffer
			if code := r.print(&w); code != tt.code || !strings.Contains(w.String(), tt.says) {
				t.Errorf("exit %d, want %d with %q:\n%s", code, tt.code, tt.says, w.String())
			}
		})
	}
}

// Output that cannot be read to its end is an error: what came after it is not
// known.
func TestScanSaysWhatItCouldNotRead(t *testing.T) {
	t.Parallel()
	line := strings.Repeat("x", 1<<26+1)
	if n, err := newReport().scan("-", strings.NewReader(`{"Action":"pass","Package":"p"}`+"\n"+line+"\n")); n != 1 || err == nil {
		t.Errorf("%d events and error %v, want 1 and an error", n, err)
	}
}

// A tag that nothing in the module asks for is refused, where go test would run
// without it.
func TestMisspeltTagRefused(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..", "..")
	if err := checkTags(root, strings.Split(defaultSets, ";")); err != nil {
		t.Error(err)
	}
	err := checkTags(root, []string{"-", "quickjs_jit quickjs_wsam"})
	if err == nil || !strings.HasSuffix(err.Error(), "asks for quickjs_wsam") {
		t.Errorf("a misspelt tag: %v", err)
	}
	// A tag that only a module within the module asks for.
	dir := t.TempDir()
	for name, text := range map[string]string{
		"go.mod": "module outer\n", "a.go": "//go:build ours\n\npackage outer\n",
		"sub/b.go":      "//go:build oursub\n\npackage sub\n",
		"inner/go.mod":  "module inner\n",
		"inner/x/in.go": "//go:build theirs\n\npackage x\n",
	} {
		name = filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := checkTags(dir, []string{"ours oursub"}); err != nil {
		t.Error(err)
	}
	if err := checkTags(dir, []string{"ours theirs"}); err == nil || !strings.HasSuffix(err.Error(), "asks for theirs") {
		t.Errorf("a tag of a module within: %v", err)
	}
}

// The report goes into this toolchain's sigpanic, once, after its start.
func TestPatchFindsSigpanic(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile(filepath.Join(runtime.GOROOT(), "src", "runtime", "signal_unix.go"))
	if err != nil {
		t.Skipf("no toolchain sources: %v", err)
	}
	got, err := patch(src)
	if err != nil {
		t.Fatal(err)
	}
	i := bytes.Index(got, []byte("func sigpanic() {"))
	j := bytes.Index(got, []byte(patchReport))
	if i < 0 || j < i || bytes.Count(got, []byte(markBegin)) != 1 {
		t.Fatalf("the report is not in sigpanic once: sigpanic at %d, report at %d", i, j)
	}
	if _, err := patch([]byte("package runtime\n")); err == nil {
		t.Error("a file without sigpanic's start was patched")
	}
}

// A run's reports are grouped by package, test and faulting line, the
// least room kept; a run with one exits 1, and a package that did not build 2.
func TestReportGroupsFaults(t *testing.T) {
	t.Parallel()
	out := func(pkg, test, l string) string {
		return `{"Action":"output","Package":"` + pkg + `","Test":"` + test + `","Output":` + quote(l+"\n") + "}\n"
	}
	block := func(room string) string {
		return out("p", "TestA", markBegin+" sig=11 addr=0x0 pc=0x1 stack=8192 room="+room) +
			out("p", "TestA", "p.f()") +
			out("p", "TestA", "\t/src/p/f.go:16 +0x68") +
			out("p", "TestA", "p.TestA(0x1)") +
			out("p", "TestA", "\t/src/p/f_test.go:24 +0x25") +
			out("p", "TestA", markEnd)
	}
	r := newReport()
	run := block("3720") + out("p", "TestB", "ok") + block("1536") +
		`{"Action":"fail","Package":"q","Test":"TestC"}` + "\n" +
		`{"Action":"fail","Package":"q"}` + "\n" +
		`{"Action":"pass","Package":"p"}` + "\n"
	if n, err := r.scan("-", strings.NewReader(run)); n == 0 || err != nil {
		t.Fatalf("%d events read, error %v", n, err)
	}
	var w bytes.Buffer
	if code := r.print(&w); code != 1 {
		t.Fatalf("exit %d, want 1:\n%s", code, w.String())
	}
	if !strings.Contains(w.String(), "2 recovered faults at /src/p/f.go:16 in p TestA (tags -), least room below SP 1536 bytes") ||
		!strings.Contains(w.String(), "tests failed (not counted here): -|q") {
		t.Errorf("report:\n%s", w.String())
	}

	r = newReport()
	r.scan("-", strings.NewReader(`{"ImportPath":"q.test","Action":"build-fail"}`+"\n"))
	if code := r.print(&w); code != 2 {
		t.Errorf("a package that did not build: exit %d, want 2", code)
	}
}

// quote is s as a JSON string.
func quote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, c := range s {
		switch c {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(c)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		default:
			b.WriteRune(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}
