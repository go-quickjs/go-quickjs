package vm

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// layoutCheck is what internal/cmd/layoutpad -check said of the tree: why it
// did not run, or its output and exit status. The status' bits say what is
// wrong: 1, an anchor off its target or its page; 4, an equality function
// layouteq.txt does not list.
type layoutCheck struct {
	skip string
	out  string
	code int
	err  error
}

// layoutChecked runs internal/cmd/layoutpad -check, once for the tests that
// read it: it builds internal/cmd/v8bench as the targets were measured --
// plain, with the JIT, with the WebAssembly engine and with both -- some 40
// seconds, under a few from the build cache. It builds nothing where the
// toolchain is not the one layoutlock.txt names or the platform has no
// targets there: the targets are one toolchain's layout on each platform.
var layoutChecked = sync.OnceValue(func() layoutCheck {
	b, err := os.ReadFile("layoutlock.txt")
	if err != nil {
		return layoutCheck{err: err}
	}
	var toolchain string
	platform := false
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) == 2 && f[0] == "toolchain":
			toolchain = f[1]
		case len(f) == 3 && f[0] == "config" && f[1] == runtime.GOOS+"/"+runtime.GOARCH:
			platform = true
		}
	}
	if toolchain != runtime.Version() {
		return layoutCheck{skip: "the layout lock's targets are " + toolchain + "'s layout, and this is " + runtime.Version()}
	}
	if !platform {
		return layoutCheck{skip: "the layout lock has no targets for " + runtime.GOOS + "/" + runtime.GOARCH}
	}
	gotool := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(gotool); err != nil {
		if gotool, err = exec.LookPath("go"); err != nil {
			return layoutCheck{skip: "no go command"}
		}
	}
	dir, err := os.MkdirTemp("", "layoutcheck")
	if err != nil {
		return layoutCheck{err: err}
	}
	defer os.RemoveAll(dir)
	// The tool's own builds run the go command the test does.
	env := append(os.Environ(), "PATH="+filepath.Dir(gotool)+string(os.PathListSeparator)+os.Getenv("PATH"))
	tool := filepath.Join(dir, "layoutpad.exe")
	build := exec.Command(gotool, "build", "-o", tool, "../cmd/layoutpad")
	build.Env = env
	if out, err := build.CombinedOutput(); err != nil {
		return layoutCheck{out: string(out), err: err}
	}
	cmd := exec.Command(tool, "-check")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	c := layoutCheck{out: string(out)}
	var exit *exec.ExitError
	switch {
	case err == nil:
	case !errors.As(err, &exit):
		c.err = err
	case exit.ExitCode() == 3:
		c.skip = c.out
	case exit.ExitCode()&^(1|4) != 0:
		c.err = err
	default:
		c.code = exit.ExitCode()
	}
	return c
})

// checkedLayout is layoutChecked's answer for a test of the lock, which it
// skips under -short and where the check did not run, and fails where the
// check itself failed.
func checkedLayout(t *testing.T) layoutCheck {
	t.Helper()
	c := layoutChecked()
	if c.err != nil {
		t.Fatalf("the layout was not checked: %v\n%s", c.err, c.out)
	}
	if c.skip != "" {
		t.Skip(c.skip)
	}
	return c
}

// TestLayoutLock fails where the layout lock has drifted: where a change
// moved an anchor of layoutlock.txt -- the hot code's, the Go runtime's hot
// data's -- away from its target, which go generate ./internal/vm puts it
// back to, or a code anchor a page from the address layoutlock.txt records
// for it, which a pad grown past what the code before it shrank does.
func TestLayoutLock(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("builds internal/cmd/v8bench four times")
	}
	c := checkedLayout(t)
	if c.code&1 == 0 {
		t.Logf("%s", c.out)
		return
	}
	t.Fatalf("%s\nThe hot code or data has moved from the layout lock's targets: run go generate ./internal/vm "+
		"(go run ./internal/cmd/layoutpad), which pads it back, and commit the pads. An anchor a page off "+
		"is a pad grown past a page: move what grew in its range after its anchor (docs/optimizing.md, "+
		"\"The layout lock\"), or record the move with go run ./internal/cmd/layoutpad -pages.", c.out)
}

// TestNoNewEqualityFunctions fails where a build has an equality function
// the compiler made (type:.eq.*) that layouteq.txt does not list. It is
// apart from TestLayoutLock, which fails after most changes until the pads
// are made again: no pad mends this one.
func TestNoNewEqualityFunctions(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("builds internal/cmd/v8bench four times")
	}
	c := checkedLayout(t)
	if c.code&4 == 0 {
		return
	}
	var lines []string
	for _, line := range strings.Split(c.out, "\n") {
		if strings.Contains(line, "equality function") {
			lines = append(lines, line)
		}
	}
	t.Fatalf("%s\nThis is no matter of the pads: a type now has an equality function the compiler makes, which "+
		"layouteq.txt does not list (docs/optimizing.md, \"Equality functions\").", strings.Join(lines, "\n"))
}
