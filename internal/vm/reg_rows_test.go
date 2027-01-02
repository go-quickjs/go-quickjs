package vm

import (
	"strings"
	"testing"
)

// TestCalledCallsInARow: calls, and templates with a tag, of what the one before gave.
func TestCalledCallsInARow(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	v, err := r.Run(compileForTest(t, `var n = 0; function f() { n++; return f } f`+strings.Repeat("(1, 2, 3, 4)", 4900)+strings.Repeat("`a${1}`", 4900)+`; String(n)`))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.strGo(v.String()); got != "9800" {
		t.Errorf("%s calls, want 9800", got)
	}
}
