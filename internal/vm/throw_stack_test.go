package vm

import (
	"slices"
	"testing"
)

func TestThrowKeepsStackAcrossCalls(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	src := "throw 7"
	for depth := 1; depth <= 6; depth++ {
		_, err := r.Run(compileForTest(t, src))
		th, ok := err.(*Thrown)
		if !ok || th.Value.Number() != 7 || th.Cause() != nil {
			t.Fatalf("depth %d: %v", depth, err)
		}
		stack := th.Stack()
		if len(stack) != depth {
			t.Fatalf("depth %d: %v", depth, stack)
		}
		_, err = r.Run(compileForTest(t, "throw 9"))
		if err == nil || th.Value.Number() != 7 || !slices.Equal(th.Stack(), stack) {
			t.Fatalf("depth %d: later throw changed the exception", depth)
		}
		src = "(function nested(){" + src + "})()"
	}
}
