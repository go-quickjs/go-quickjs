// Package lockbuild says whether a benchmark binary was built as the
// layout lock's targets are measured (internal/cmd/layoutpad,
// docs/optimizing.md): go build -buildvcs=false, CGO_ENABLED=0 and
// GOAMD64=v1. The lock holds the Go runtime's hot variables only modulo
// 64, and only in such a build. VCS stamping writes the revision, its
// time and whether the tree had changes into the binary's data, which
// moves the data after it: builds of one commit put writeBarrier and
// mheap_ 160 bytes apart, off their targets.
// The timing tools refuse such a binary unless forced. v8bench itself
// does not look: reading its own build information links runtime/debug's
// parser into it, a compiler-generated equality function with it, and
// moves what the lock holds.
package lockbuild

import (
	"debug/buildinfo"
	"fmt"
	"runtime/debug"
	"strings"
)

// Args are the go build flags, and Env the environment, the lock's
// targets are measured in.
var (
	Args = []string{"-buildvcs=false"}
	Env  = []string{"CGO_ENABLED=0", "GOAMD64=v1", "GOFLAGS="}
)

// Problems lists how a build of information bi differs from one made
// with Args and Env, none where it does not.
func Problems(bi *debug.BuildInfo) []string {
	var p []string
	amd64 := false
	for _, s := range bi.Settings {
		if s.Key == "GOARCH" && s.Value == "amd64" {
			amd64 = true
		}
	}
	for _, s := range bi.Settings {
		switch {
		case s.Key == "vcs":
			p = append(p, "VCS-stamped ("+s.Value+"): build with -buildvcs=false")
		case s.Key == "CGO_ENABLED" && s.Value != "0":
			p = append(p, "CGO_ENABLED="+s.Value+": build with CGO_ENABLED=0")
		case s.Key == "GOAMD64" && amd64 && s.Value != "v1":
			p = append(p, "GOAMD64="+s.Value+": build with GOAMD64=v1")
		}
	}
	return p
}

// File is Problems of the binary at path.
func File(path string) ([]string, error) {
	bi, err := buildinfo.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Problems(bi), nil
}

// Check is an error naming the binary at path and its Problems, or nil
// where it has none or force is set.
func Check(path string, force bool) error {
	p, err := File(path)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if len(p) == 0 || force {
		return nil
	}
	return fmt.Errorf("%s is not built as the layout lock is measured, so its data may lie off the lock's targets: %s (-force runs it anyway)", path, strings.Join(p, "; "))
}
