// Package crash is the compilers' crash: a panic in a compile of the JIT
// -- the lowering, the SSA's build, the backend, the baseline's -- that no
// part of it raised on purpose to refuse, which is a bug. Each place that
// recovers a compile's panic makes it an Error, which the VM counts and
// reports apart from the refusals (-jitreport's "CRASHED"), and which a
// test's runtime panics with again, so that a test fails on it where a
// refusal would have passed it by.
package crash

import (
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
)

// ErrCompilerCrash is what every crash's error wraps.
var ErrCompilerCrash = errors.New("jit: the compiler crashed")

// Error is a crash: the panic's value and the first frames of the stack it
// was raised on, as debug.Stack gives them.
type Error struct {
	// Not comparable: nothing compares crashes, and an equality function
	// made for it would move the code after it (the VM's layout lock).
	_     [0]func()
	Value any
	Stack string
}

func (e *Error) Error() string { return fmt.Sprintf("%v: %v", ErrCompilerCrash, e.Value) }

func (e *Error) Unwrap() error { return ErrCompilerCrash }

// stackFrames is how many of the stack's frames, from the panic's, an
// Error keeps.
const stackFrames = 12

// Of is the crash of a panic whose value is v, called from the deferred
// function that recovered it, on the stack it was raised on: v itself if
// it is a crash already, which a recovery further out passes on.
func Of(v any) *Error {
	if e, ok := v.(*Error); ok {
		return e
	}
	return &Error{Value: v, Stack: frames(string(debug.Stack()))}
}

// frames is the frames of stack from the panic's caller on, stackFrames of
// them: each a function's line and its file's.
func frames(stack string) string {
	lines := strings.Split(stack, "\n")
	// The frames past the runtime's panic, where the panic was raised.
	for i, l := range lines {
		if strings.HasPrefix(l, "panic(") {
			lines = lines[i+2:]
			break
		}
	}
	if n := 2 * stackFrames; len(lines) > n {
		lines = lines[:n]
	}
	return strings.Join(lines, "\n")
}
