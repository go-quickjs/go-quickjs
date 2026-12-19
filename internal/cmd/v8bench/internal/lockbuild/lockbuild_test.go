package lockbuild

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
)

// A build stamped with its VCS state, with cgo or with another GOAMD64 is
// named for each; one made as the lock is measured is not.
func TestProblems(t *testing.T) {
	t.Parallel()
	set := func(kv ...string) *debug.BuildInfo {
		bi := &debug.BuildInfo{}
		for i := 0; i < len(kv); i += 2 {
			bi.Settings = append(bi.Settings, debug.BuildSetting{Key: kv[i], Value: kv[i+1]})
		}
		return bi
	}
	for _, c := range []struct {
		bi   *debug.BuildInfo
		want []string
	}{
		{set("GOARCH", "amd64", "CGO_ENABLED", "0", "GOAMD64", "v1"), nil},
		{set("GOARCH", "arm64", "CGO_ENABLED", "0", "GOARM64", "v8.0"), nil},
		{set("GOARCH", "amd64", "CGO_ENABLED", "0", "GOAMD64", "v1", "vcs", "git", "vcs.revision", "abc", "vcs.modified", "true"), []string{"VCS-stamped"}},
		{set("GOARCH", "amd64", "CGO_ENABLED", "1", "GOAMD64", "v1"), []string{"CGO_ENABLED=1"}},
		{set("GOARCH", "amd64", "CGO_ENABLED", "0", "GOAMD64", "v3"), []string{"GOAMD64=v3"}},
	} {
		got := Problems(c.bi)
		if len(got) != len(c.want) || !slices.EqualFunc(got, c.want, strings.HasPrefix) {
			t.Errorf("Problems(%v) = %q, want ones starting %q", c.bi.Settings, got, c.want)
		}
	}
}

// A main package built in a git checkout with Args and Env passes Check;
// built with -buildvcs=true it is refused, and passes when forced.
func TestCheckBuilds(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("builds two binaries")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	write := func(name, s string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("go.mod", "module example.com/m\n\ngo 1.25\n")
	write("main.go", "package main\n\nfunc main() {}\n")
	run := func(env []string, name string, args ...string) {
		c := exec.Command(name, args...)
		c.Dir, c.Env = dir, append(os.Environ(), env...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%s %v: %v\n%s", name, args, err, out)
		}
	}
	gitEnv := []string{"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com"}
	run(gitEnv, "git", "init", "-q")
	run(gitEnv, "git", "add", ".")
	run(gitEnv, "git", "commit", "-q", "-m", "m")
	good, stamped := filepath.Join(dir, "good.exe"), filepath.Join(dir, "stamped.exe")
	run(append(Env, "GOWORK=off"), "go", append(append([]string{"build"}, Args...), "-o", good, ".")...)
	run(append(Env, "GOWORK=off"), "go", "build", "-buildvcs=true", "-o", stamped, ".")
	if err := Check(good, false); err != nil {
		t.Errorf("Check(good): %v", err)
	}
	if err := Check(stamped, false); err == nil || !strings.Contains(err.Error(), "VCS-stamped") {
		t.Errorf("Check(stamped) = %v, want it refused as VCS-stamped", err)
	}
	if err := Check(stamped, true); err != nil {
		t.Errorf("Check(stamped, forced) = %v, want nil", err)
	}
}
