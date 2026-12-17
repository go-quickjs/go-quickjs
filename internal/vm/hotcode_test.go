package vm

import (
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// TestHotCodeIsPlain reads what Go makes of two loops in a build of
// cmd/qjs, each of which a change elsewhere had made slower with no test
// to say so:
//
//   - fillValues, Array.prototype.fill's loop, has no padding in a turn. Go
//     pads a jump that would cross a 32-byte boundary, and where the loop
//     was within a larger function, code before it decided whether each
//     turn ran it.
//   - JSON.parse's parseObject asks nothing about index keys of its own: an
//     object with one leaves its loop (parseObjectFrom).
func TestHotCodeIsPlain(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("builds and disassembles cmd/qjs")
	}
	gotool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command")
	}
	exe := filepath.Join(t.TempDir(), "qjs.exe")
	if out, err := exec.Command(gotool, "build", "-o", exe, "../../cmd/qjs").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	code := func(name string) []string {
		out, err := exec.Command(gotool, "tool", "objdump", "-s", name+"$", exe).CombinedOutput()
		if err != nil {
			t.Fatalf("objdump: %v\n%s", err, out)
		}
		var lines []string
		for _, l := range strings.Split(string(out), "\n") {
			if f := strings.Fields(l); len(f) > 3 && strings.Contains(f[0], ".go:") {
				lines = append(lines, l)
			}
		}
		if len(lines) == 0 {
			t.Fatalf("no code of %s", name)
		}
		return lines
	}

	// A turn is the code of the assignment, from its first instruction to
	// its last: the loop's own line has the entry's padding too.
	if runtime.GOARCH == "amd64" {
		indexed := regexp.MustCompile(`, (0x[0-9a-f]+|0)\(\w+\)\(\w+\*\d\)$`)
		fill, line := code(`vm\.fillValues`), ""
		for _, l := range fill {
			// The only stores through an index register: an element's words.
			if f := strings.Fields(l); indexed.MatchString(strings.TrimSpace(l)) {
				line = f[0]
			}
		}
		first, last := -1, -1
		for i, l := range fill {
			if strings.Fields(l)[0] == line {
				if first < 0 {
					first = i
				}
				last = i
			}
		}
		if first < 0 {
			t.Fatalf("no element's store in fillValues:\n%s", strings.Join(fill, "\n"))
		}
		for _, l := range fill[first : last+1] {
			if strings.HasPrefix(strings.Fields(l)[3], "NOP") {
				t.Errorf("fillValues' loop runs padding: %s", strings.Join(strings.Fields(l), " "))
			}
		}
	}
	for _, l := range code(`vm\.\(\*jsonParser\)\.parseObject`) {
		if strings.Contains(l, "arrayIndexOf") || strings.Contains(l, "jsonIndexKey") || strings.Contains(l, "putIndices") {
			t.Errorf("parseObject asks about index keys: %s", strings.Join(strings.Fields(l), " "))
		}
	}
}
