package jit

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// compilerInlining is the small functions the compilers' hot loops call
// for every instruction they emit or value they build, by architecture and
// package, which must stay within Go's inliner's budget (a cost of 80): a
// label bound or asked for, the assemblers' room checked before a piece
// of code (HasRoom, beside Ensure's growth out of line), the baseline
// tier's cold items and stubs queued (laterK, stub, their growth out of
// line), and the SSA builder's question of a site's host (host, its
// first ask out of line). One grown past the budget is a call in every
// caller, which no other test fails and the compile's time shows only as
// a few per cent.
var compilerInlining = []struct {
	arch, pkg string
	funcs     []string
}{
	{"amd64", "asm/amd64", []string{"(*Asm).Bind", "(*Asm).Offset", "(*Asm).HasRoom", "(*Asm).NewLabel", "(*Asm).NewLabels", "(*Asm).Len", "(*Asm).emit", "(*Asm).emit2", "(*Asm).fixAt", "(*Asm).room"}},
	{"arm64", "asm/arm64", []string{"(*Asm).Bind", "(*Asm).Offset", "(*Asm).HasRoom", "(*Asm).NewLabel", "(*Asm).NewLabels", "(*Asm).Len", "(*Asm).Word", "(*Asm).emit"}},
	{"amd64", "baseline", []string{"(*Compiler).laterK", "(*Compiler).stub"}},
	{"arm64", "baseline", []string{"(*Compiler).laterK", "(*Compiler).stub"}},
	{"amd64", "ssa", []string{"(*builder).host"}},
}

// TestCompilerInlining builds each package of compilerInlining for its
// architecture with -gcflags=-m and fails for each function the compiler
// does not report it can inline, as internal/vm's TestIntendedInlining
// does for the interpreter's. Skipped under -short: the builds take some
// seconds unless the build cache has them.
func TestCompilerInlining(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("builds the compilers' packages with -gcflags=-m")
	}
	gotool := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(gotool); err != nil {
		if gotool, err = exec.LookPath("go"); err != nil {
			t.Skip("no go command")
		}
	}
	can := regexp.MustCompile(`: can inline (\S+)`)
	const module = "github.com/go-quickjs/go-quickjs/internal/jit/"
	for _, c := range compilerInlining {
		t.Run(c.arch+"/"+c.pkg, func(t *testing.T) {
			t.Parallel()
			args := []string{"build", "-gcflags=" + module + c.pkg + "=-m", "./" + c.pkg}
			cmd := exec.Command(gotool, args...)
			cmd.Env = append(os.Environ(), "GOARCH="+c.arch, "GOOS=linux", "CGO_ENABLED=0")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("GOARCH=%s go %s: %v\n%s", c.arch, strings.Join(args, " "), err, out)
			}
			inlinable := map[string]bool{}
			for _, m := range can.FindAllStringSubmatch(string(out), -1) {
				inlinable[m[1]] = true
			}
			for _, fn := range c.funcs {
				if !inlinable[fn] {
					t.Errorf("%s is no longer inlinable (%s, %s): it has grown past the inliner's budget, or calls what has", fn, c.arch, c.pkg)
				}
			}
		})
	}
}
