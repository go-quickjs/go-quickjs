package crash

import (
	"errors"
	"strings"
	"testing"
)

// crashes is a crash recovered: a panic of the test's, not a nil
// dereference, since a hardware fault recovered on a small stack corrupts
// memory on Windows (golang/go#81238).
func crashes() (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = Of(v)
		}
	}()
	panic(errors.New("a crash, a test's"))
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
	if !strings.Contains(err.Error(), "a crash, a test's") {
		t.Errorf("message %q", err.Error())
	}
	if first := strings.SplitN(e.Stack, "\n", 2)[0]; !strings.Contains(first, "crash.crashes") {
		t.Errorf("stack starts at %q, want crashes", first)
	}
	if Of(e) != e {
		t.Errorf("a crash recovered again is another")
	}
}
