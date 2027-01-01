package mir

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// What a call's records share is a node of the frame's tree made anew where the
// call before it took others: the check of the records, which decides them again
// once all calls are, takes two of the same nodes for the same.
func TestSameShared(t *testing.T) {
	t.Parallel()
	c := &core{f: &ssa.Func{}}
	c.shareCalls()
	x, y, z := c.callTreeNode([]uint32{0}, true), c.callTreeNode([]uint32{1}, true), c.callTreeNode([]uint32{2}, true)
	first, other := c.callSharedNode([]uint32{x, y}), c.callSharedNode([]uint32{x, z})
	again := c.callSharedNode([]uint32{x, y})
	if again == first {
		t.Fatal("the node is kept: nothing to compare")
	}
	for _, k := range []struct {
		a, b uint32
		same bool
	}{{first, first, true}, {first, again, true}, {first, other, false}, {x, y, false}, {x, first, false}, {0, 0, true}, {0, x, false}, {x, 0, false}} {
		if got := c.sameShared(k.a, k.b); got != k.same {
			t.Errorf("nodes %d and %d: %v, want %v", k.a, k.b, got, k.same)
		}
	}
}
