package main

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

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
// least room kept; a run with one exits 1, a package that did not build 2,
// and a failed test alone 0.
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
	if n := r.scan("-", strings.NewReader(run)); n == 0 {
		t.Fatal("no events read")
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
	r.scan("quickjs_jit", strings.NewReader(`{"Action":"fail","Package":"q","Test":"TestC"}`+"\n"+`{"Action":"fail","Package":"q"}`+"\n"))
	if code := r.print(&w); code != 0 {
		t.Errorf("a failed test alone: exit %d, want 0", code)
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
