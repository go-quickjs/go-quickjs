package conformance_test

import (
	"os"
	"testing"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/lanetest"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// An allocation in a runtime that nobody has panics.
func init() { vm.HeapsShut = true }

// TestMain prints what the program is built of and how often each check of
// the heap ran, where the environment asks for it (lanetest.Report), and fails
// a lane of native code whose runtimes have no JIT (hostaccess.JITRequired).
func TestMain(m *testing.M) {
	rc := m.Run()
	rt := quickjs.New(quickjs.WithJIT())
	rc = hostaccess.JITRequired(rt, rc)
	rt.Close()
	os.Exit(lanetest.Report(rc))
}
