package baselinegen

import (
	"reflect"
	"runtime"
	"testing"
)

// TestReadArch checks that the routines are read of a build for this
// program's architecture, whatever the go command builds for by default.
func TestReadArch(t *testing.T) {
	// Serial: sets the process's environment.
	if testing.Short() {
		t.Skip("builds package vm")
	}
	if runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		t.Skip("a 64-bit host reads the routines")
	}
	want, err := Read(runtime.GOARCH, []string{"quickjs_jit"})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOARCH", "386")
	got, err := Read(runtime.GOARCH, []string{"quickjs_jit"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Error("the routines read are another build's where GOARCH names one")
	}
}
