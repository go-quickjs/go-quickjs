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

// allocateInlines are the methods allocate calls in its loops -- the
// scratch lists, the locations, the calls' saves an interval the scan
// places in a free register lives across -- which the compiler inlines at
// each call while allocate's body is within its size for a large function
// and each is within the inliner's budget. Past the first, the compiler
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
	lines, first, last := allocateLines(string(src))
	if first < 0 || last < 0 {
		t.Fatal("no allocate in core.go")
	}
	// calls counts, by line and method, the calls allocate makes.
	type site struct {
		line int
		fn   string
	}
	calls := map[site]int{}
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
	out, err := exec.Command(gotool, "build", "-gcflags=github.com/go-quickjs/go-quickjs/internal/jit/mir=-m", ".").CombinedOutput()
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
	seen := map[string]bool{}
	for s, n := range calls {
		seen[s.fn] = true
		if inlined[s] < n {
			t.Errorf("allocate's call of %s at core.go:%d is not inlined: its body is past the compiler's size for a large function, or %s has grown", s.fn, s.line, s.fn)
		}
	}
	for _, fn := range allocateInlines {
		if !seen[fn] {
			t.Errorf("allocate calls no %s: allocateInlines is out of date", fn)
		}
	}
}

// allocateLines are src's lines, a line's \r dropped where the checkout
// ends its lines with \r\n (git's autocrlf, as Windows' runners have it),
// and the first and the last of allocate's, counted from 1, from its
// declaration to the brace that closes it, or -1.
func allocateLines(src string) (lines []string, first, last int) {
	lines = strings.Split(strings.ReplaceAll(src, "\r\n", "\n"), "\n")
	first, last = -1, -1
	for i, l := range lines {
		if first < 0 && strings.HasPrefix(l, "func (c *core) allocate() error {") {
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
