package regexpgen

import (
	"reflect"
	"testing"
)

// TestReadLayoutArch checks that the layout read is that of a build for
// this program's architecture, whatever the go command builds for by
// default.
func TestReadLayoutArch(t *testing.T) {
	// Serial: sets the process's environment.
	if testing.Short() {
		t.Skip("builds package vm")
	}
	want, err := ReadLayout([]string{"quickjs_jit"})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOARCH", "386")
	got, err := ReadLayout([]string{"quickjs_jit"})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Error("the layout read is another architecture's where GOARCH names one")
	}
}
