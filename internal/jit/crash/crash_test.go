package crash

import (
	"errors"
	"strings"
	"testing"
)

func crashes() (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = Of(v)
		}
	}()
	var m map[string]*int
	return errors.New(string(rune(*m["x"])))
}

// TestOfKeepsThePanicsFrames: a crash recovered is ErrCompilerCrash, its
// message the panic's, its stack the frames from where it was raised; and
// a crash recovered again is the same.
func TestOfKeepsThePanicsFrames(t *testing.T) {
	t.Parallel()
	err := crashes()
	var e *Error
	if !errors.As(err, &e) || !errors.Is(err, ErrCompilerCrash) {
		t.Fatalf("%v: not a crash", err)
	}
	if !strings.Contains(err.Error(), "nil pointer dereference") {
		t.Errorf("message %q", err.Error())
	}
	if first := strings.SplitN(e.Stack, "\n", 2)[0]; !strings.Contains(first, "crash.crashes") {
		t.Errorf("stack starts at %q, want crashes", first)
	}
	if Of(e) != e {
		t.Errorf("a crash recovered again is another")
	}
}
