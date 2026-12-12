//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestNoFramePointerUnbounded: Go makes no pointer into a frame of native
// code -- a header word, an argument area, a keep cell -- by adding an
// offset to a level's window or operands' first, whose sum may lie past
// the VM stack's backing array (a frame Go expanded near its end): every
// such address goes through jitStackWord, which makes none outside it.
// A pointer past the array had the collector fail ("found bad pointer in
// Go heap"); a new site of the old kind fails here.
func TestNoFramePointerUnbounded(t *testing.T) {
	t.Parallel()
	bad := regexp.MustCompile(`abi\.HeaderWord\(|\.HeaderAt\(|unsafe\.Add\(jitLevelOf\(`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			if bad.MatchString(line) && !strings.HasPrefix(strings.TrimSpace(line), "//") {
				t.Errorf("%s:%d: a frame's address made a pointer unbounded (use jitStackWord): %s", name, i+1, strings.TrimSpace(line))
			}
		}
	}
}
