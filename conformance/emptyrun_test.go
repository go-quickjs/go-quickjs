package conformance_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// A run that ran no test of the suite passes only as the skip go test ./...
// meets without a checkout: with a -conformance flag and no checkout, or
// with a checkout and no test under the directories named, it fails. The
// runs are this binary's, each a process, since the flags and TEST262_DIR
// are the process's.
func TestEmptyRunFails(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	for _, dir := range []string{"harness", "test/language", "test/staging"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, src := range map[string]string{
		"harness/assert.js": "",
		// Neither is a test: one is imported by others, the other's
		// directory is left out of every run.
		"test/language/a_FIXTURE.js": "0;",
		"test/staging/a.js":          "0;",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, dir string
		args      []string
		pass      bool
		want      string
	}{
		{name: "no checkout", pass: true, want: "--- SKIP: TestConformance"},
		{name: "no checkout, a directory", args: []string{"-conformance.dir=language"}, want: "no test262 checkout found for -conformance.dir: set TEST262_DIR"},
		{name: "no checkout, a mode", args: []string{"-conformance.debugger"}, want: "no test262 checkout found for -conformance.debugger: set TEST262_DIR"},
		{name: "no checkout, required", args: []string{"-conformance.required"}, want: "no test262 checkout found for -conformance.required: set TEST262_DIR"},
		{name: "no checkout there", dir: t.TempDir(), want: "is not a test262 checkout"},
		{name: "no test in the directory", dir: root, args: []string{"-conformance.dir=language"}, want: "no test under language of "},
		{name: "a directory left out", dir: root, args: []string{"-conformance.dir=staging"}, want: "no test under staging of "},
		{name: "no such directory", dir: root, args: []string{"-conformance.dir=langauge"}, want: "loading tests: "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestConformance$", "-test.count=1", "-test.v"}, tc.args...)...)
			cmd.Env = append(os.Environ(), "TEST262_DIR="+tc.dir)
			out, err := cmd.CombinedOutput()
			if _, exited := err.(*exec.ExitError); err != nil && !exited {
				t.Fatal(err)
			}
			if pass := err == nil; pass != tc.pass || !strings.Contains(string(out), tc.want) {
				t.Errorf("passed %v, want %v with %q:\n%s", pass, tc.pass, tc.want, out)
			}
		})
	}
}
