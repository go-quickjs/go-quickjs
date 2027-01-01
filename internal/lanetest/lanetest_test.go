package lanetest

import (
	"runtime"
	"strings"
	"testing"
)

func TestBuild(t *testing.T) {
	t.Parallel()
	got := build()
	for _, want := range []string{"commit ", runtime.Version() + " " + runtime.GOOS + "/" + runtime.GOARCH, "JIT ", "stack scan "} {
		if !strings.Contains(got, want) {
			t.Errorf("%q does not name %q", got, want)
		}
	}
}
