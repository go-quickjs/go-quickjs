package mir

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// allocateInlines are the methods allocate and its scan (scan) call in
// their loops -- the scratch lists, the locations, the calls' saves an
// interval the scan places in a free register lives across -- which the
// compiler inlines at each call while the caller's body is within its size
// for a large function and each is within the inliner's budget. Past the first, the compiler
// inlines none of allocate's calls of more than a few nodes, and each of
// these is a call where it was a few instructions: weighing the saves
// inside allocate's body had done so (now callSaves, out of it).
var allocateInlines = []string{"ints", "bools", "int32s", "intervalRefs", "setLoc", "locAt", "appendSaved", "across"}

// receivers are, by method of allocateInlines, what allocate calls it on
// where that is not the core: the calls' saves (callSaves).
var receivers = map[string]string{"across": "saves."}

// TestAllocateInlinesItsCalls builds the package with -gcflags=-m and fails
// where a call allocate makes to one of allocateInlines, in its own body or
// a closure of it, is not inlined. It is skipped under -short, as it builds
// the package.
func TestAllocateInlinesItsCalls(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the package with -gcflags=-m")
	}
	t.Parallel()
	gotool := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(gotool); err != nil {
		if gotool, err = exec.LookPath("go"); err != nil {
			t.Skip("no go command")
		}
	}
	src, err := os.ReadFile("core.go")
	if err != nil {
		t.Fatal(err)
	}
	// calls counts, by line and method, the calls allocate and scan make.
	type site struct {
		line int
		fn   string
	}
	calls := map[site]int{}
	for _, decl := range []string{allocateDecl, scanDecl} {
		lines, first, last := funcLines(string(src), decl)
		if first < 0 || last < 0 {
			t.Fatalf("no %q in core.go", decl)
		}
		for i, l := range lines[first-1 : last] {
			if c := strings.TrimSpace(l); strings.HasPrefix(c, "//") {
				continue
			}
			for _, fn := range allocateInlines {
				recv := "c."
				if r, ok := receivers[fn]; ok {
					recv = r
				}
				if n := strings.Count(l, recv+fn+"("); n != 0 {
					calls[site{first + i, fn}] += n
				}
			}
		}
	}
	cmd := exec.Command(gotool, "build", "-gcflags=github.com/go-quickjs/go-quickjs/internal/jit/mir=-m", ".")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build -gcflags=-m: %v\n%s", err, out)
	}
	inlined := map[site]int{}
	// The compiler names the file by a path of the platform's separators:
	// core.go after either, or at the line's start.
	re := regexp.MustCompile(`(?m)(?:^|[\\/])core\.go:(\d+):\d+: inlining call to \(\*(?:core|callSaves)\)\.(\w+)`)
	for _, m := range re.FindAllStringSubmatch(string(out), -1) {
		n, _ := strconv.Atoi(m[1])
		inlined[site{n, m[2]}]++
	}
	if len(inlined) == 0 {
		// No inlining of allocate's at all: what the build printed, not one
		// error a call -- once seen in a gate's lanes, not reproduced since,
		// its cause not known.
		lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
		head, tail := lines[:min(5, len(lines))], lines[max(0, len(lines)-5):]
		t.Fatalf("go build -gcflags=-m printed no inlining of allocate's calls: exit %d, %d bytes, %d lines; first:\n%s\nlast:\n%s",
			cmd.ProcessState.ExitCode(), len(out), len(lines), strings.Join(head, "\n"), strings.Join(tail, "\n"))
	}
	seen := map[string]bool{}
	for s, n := range calls {
		seen[s.fn] = true
		if inlined[s] < n {
			t.Errorf("the call of %s at core.go:%d is not inlined: its body is past the compiler's size for a large function, or %s has grown", s.fn, s.line, s.fn)
		}
	}
	for _, fn := range allocateInlines {
		if !seen[fn] {
			t.Errorf("neither allocate nor scan calls %s: allocateInlines is out of date", fn)
		}
	}
}

// allocateDecl and scanDecl begin allocate's and its scan's declarations.
const (
	allocateDecl = "func (c *core) allocate() error {"
	scanDecl     = "func (c *core) scan(sc *scanState) {"
)

// allocateLines is funcLines of allocate.
func allocateLines(src string) (lines []string, first, last int) {
	return funcLines(src, allocateDecl)
}

// funcLines are src's lines, a line's \r dropped where the checkout ends
// its lines with \r\n (git's autocrlf, as Windows' runners have it), and
// the first and the last of the function declared by decl, counted from 1,
// from its declaration to the brace that closes it, or -1.
func funcLines(src, decl string) (lines []string, first, last int) {
	lines = strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	first, last = -1, -1
	for i, l := range lines {
		if first < 0 && strings.HasPrefix(l, decl) {
			first = i + 1
		} else if first >= 0 && l == "}" {
			return lines, first, i + 1
		}
	}
	return lines, first, last
}

// TestAllocateLinesCRLF finds allocate's lines in core.go as it is and with
// its lines ended by \r\n, as a Windows checkout may have them: the same.
func TestAllocateLinesCRLF(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("core.go")
	if err != nil {
		t.Fatal(err)
	}
	lf := strings.ReplaceAll(string(src), "\r\n", "\n")
	_, first, last := allocateLines(lf)
	_, cfirst, clast := allocateLines(strings.ReplaceAll(lf, "\n", "\r\n"))
	if first < 0 || last <= first || cfirst != first || clast != last {
		t.Fatalf("allocate at lines %d to %d, with CRLF at %d to %d", first, last, cfirst, clast)
	}
}

// TestScanFrame builds the package for amd64 and arm64 with -gcflags=-S
// and fails where the frame of allocate's scan (scan) is 4 KB or more: two
// of its stack slots 4,096 bytes apart, one stored and the other loaded
// soon after, are taken for one by the store's forwarding on Zen 5, which
// made the scan, inside allocate's frame of more than 8 KB, 21% to 55%
// longer in one build than in the next. It is skipped under -short, as it
// builds the package twice.
func TestScanFrame(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the package with -gcflags=-S")
	}
	t.Parallel()
	gotool := filepath.Join(runtime.GOROOT(), "bin", "go")
	if _, err := os.Stat(gotool); err != nil {
		if gotool, err = exec.LookPath("go"); err != nil {
			t.Skip("no go command")
		}
	}
	re := regexp.MustCompile(`\(\*core\)\.scan STEXT .*locals=(0x[0-9a-f]+)`)
	for _, arch := range []string{"amd64", "arm64"} {
		t.Run(arch, func(t *testing.T) {
			t.Parallel()
			cmd := exec.Command(gotool, "build", "-gcflags=github.com/go-quickjs/go-quickjs/internal/jit/mir=-S", "-o", os.DevNull, ".")
			cmd.Env = append(os.Environ(), "GOARCH="+arch, "GOOS=linux")
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("go build -gcflags=-S: %v\n%.2000s", err, out)
			}
			m := re.FindSubmatch(out)
			if m == nil {
				t.Fatal("no (*core).scan in the listing")
			}
			n, err := strconv.ParseInt(string(m[1]), 0, 64)
			if err != nil {
				t.Fatal(err)
			}
			if n >= 4096 {
				t.Errorf("scan's frame is %d bytes on %s, past 4 KB: its stack slots may alias", n, arch)
			}
		})
	}
}
