package main

import "testing"

// A command that fails, or that says nothing where something is to be built, is an error:
// with the packages it was asked for left out, the check would find nothing in none.
func TestOutputOfAFailure(t *testing.T) {
	t.Parallel()
	if out, err := output("go", "env", "GOVERSION"); err != nil || len(out) < 3 {
		t.Errorf("go env GOVERSION: %q, %v", out, err)
	}
	for _, args := range [][]string{
		{"list", "./no/such/package"},
		{"env", "HOISTCHECK_NOT_SET"},
	} {
		if out, err := output("go", args...); err == nil {
			t.Errorf("go %v: %q and no error", args, out)
		}
	}
	if out, err := output("no-such-go", "env"); err == nil {
		t.Errorf("no such command: %q and no error", out)
	}
}
