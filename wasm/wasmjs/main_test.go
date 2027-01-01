package wasmjs_test

import (
	"os"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/lanetest"
)

// TestMain prints what the program is built of and how often each check of
// the heap ran, where the environment asks for it (lanetest.Report).
func TestMain(m *testing.M) {
	rc := m.Run()
	os.Exit(lanetest.Report(rc))
}
