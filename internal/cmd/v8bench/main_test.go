package main

import (
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/v8bench"
)

func TestJITBenchmarkRequiresNativeBuild(t *testing.T) {
	if jit.Supported() {
		t.Skip("this build includes native execution")
	}
	previous := *jitFlag
	*jitFlag = true
	defer func() { *jitFlag = previous }()
	_, err := (engine{}).NewRuntime(v8bench.Host{})
	if err == nil || !strings.Contains(err.Error(), "-tags quickjs_jit") {
		t.Fatalf("native benchmark silently selected fallback: %v", err)
	}
}

// -jitheld with -jitbackground is refused without -jitonce: every compile of such a
// run was made on the spot, and its report was taken for the background's.
func TestHeldInBackground(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ held, background, once, refused bool }{
		{true, true, false, true}, {true, true, true, false}, {true, false, false, false}, {false, true, false, false},
	} {
		if err := heldInBackground(c.held, c.background, c.once); (err != nil) != c.refused {
			t.Errorf("held %v, background %v, once %v: %v, want it refused: %v", c.held, c.background, c.once, err, c.refused)
		}
	}
}
